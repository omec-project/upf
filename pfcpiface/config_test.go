// SPDX-License-Identifier: Apache-2.0
// Copyright 2022-present Open Networking Foundation

package pfcpiface

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/tailscale/hujson"
	"go.uber.org/zap"
)

func mustWriteStringToDisk(s string, path string) {
	err := os.WriteFile(path, []byte(s), 0o600)
	if err != nil {
		panic(err)
	}
}

func TestLoadConfigFile(t *testing.T) {
	t.Run("sample config is valid", func(t *testing.T) {
		s := `{
			"mode": "dpdk",
			"log_level": "info",
			"workers": 1,
			"max_sessions": 50000,
			"table_sizes": {
				"pdrLookup": 50000,
				"appQERLookup": 200000,
				"sessionQERLookup": 100000,
				"farLookup": 150000
			},
			"access": {
				"ifname": "access"
			},
			"core": {
				"ifname": "core"
			},
			"measure_upf": true,
			"measure_flow": true,
			"enable_notify_bess": true,
			"notify_sockaddr": "/pod-share/notifycp",
			"cpiface": {
				"dnn": "internet",
				"hostname": "upf",
				"http_port": "8080"
			},
			"n6_bps": 1000000000,
			"n6_burst_bytes": 12500000,
			"n3_bps": 1000000000,
			"n3_burst_bytes": 12500000,
			"qci_qos_config": [{
				"qci": 0,
				"cbs": 50000,
				"ebs": 50000,
				"pbs": 50000,
				"burst_duration_ms": 10,
				"priority": 7
			}]
		}`
		confPath := t.TempDir() + "/conf.jsonc"
		mustWriteStringToDisk(s, confPath)

		_, err := LoadConfigFile(confPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("empty config has log level info", func(t *testing.T) {
		s := `{
			"mode": "dpdk"
		}`
		confPath := t.TempDir() + "/conf.jsonc"
		mustWriteStringToDisk(s, confPath)

		conf, err := LoadConfigFile(confPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if conf.LogLevel != zap.InfoLevel {
			t.Fatalf("expected log level %v, got %v", zap.InfoLevel, conf.LogLevel)
		}
	})

	t.Run("legacy ue_ip_pool becomes a pool for cpiface.dnn", func(t *testing.T) {
		confPath := t.TempDir() + "/conf.jsonc"
		mustWriteStringToDisk(`{"mode": "dpdk", "cpiface": {"dnn": "ims", "enable_ue_ip_alloc": true, "ue_ip_pool": "10.250.0.0/16"}}`, confPath)

		conf, err := LoadConfigFile(confPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []UEIPPoolInfo{{Dnn: "ims", Pool: "10.250.0.0/16"}}
		if len(conf.CPIface.UEIPPools) != 1 || conf.CPIface.UEIPPools[0] != want[0] {
			t.Fatalf("expected pools %v, got %v", want, conf.CPIface.UEIPPools)
		}
		if !conf.CPIface.ueIPPoolLegacy || conf.CPIface.UEIPPool != "" {
			t.Fatal("a migrated ue_ip_pool must be marked legacy and cleared")
		}
	})

	t.Run("ue_ip_pools is not marked legacy", func(t *testing.T) {
		confPath := t.TempDir() + "/conf.jsonc"
		mustWriteStringToDisk(`{"mode": "dpdk", "cpiface": {"enable_ue_ip_alloc": true, "ue_ip_pools": [{"dnn": "ims", "pool": "10.251.0.0/16"}]}}`, confPath)

		conf, err := LoadConfigFile(confPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if conf.CPIface.ueIPPoolLegacy {
			t.Fatal("a ue_ip_pools configuration must not be marked legacy")
		}
	})

	t.Run("enable_ue_ip_alloc without a pool is refused", func(t *testing.T) {
		confPath := t.TempDir() + "/conf.jsonc"
		mustWriteStringToDisk(`{"mode": "dpdk", "cpiface": {"enable_ue_ip_alloc": true}}`, confPath)

		if _, err := LoadConfigFile(confPath); err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("legacy ue_ip_pool defaults to dnn internet", func(t *testing.T) {
		confPath := t.TempDir() + "/conf.jsonc"
		mustWriteStringToDisk(`{"mode": "dpdk", "cpiface": {"enable_ue_ip_alloc": true, "ue_ip_pool": "10.250.0.0/16"}}`, confPath)

		conf, err := LoadConfigFile(confPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(conf.CPIface.UEIPPools) != 1 || conf.CPIface.UEIPPools[0].Dnn != "internet" {
			t.Fatalf("unexpected pools %v", conf.CPIface.UEIPPools)
		}
	})

	t.Run("ue_ip_pool together with ue_ip_pools is refused", func(t *testing.T) {
		confPath := t.TempDir() + "/conf.jsonc"
		mustWriteStringToDisk(`{"mode": "dpdk", "cpiface": {"ue_ip_pool": "10.250.0.0/16", "ue_ip_pools": [{"dnn": "ims", "pool": "10.251.0.0/16"}]}}`, confPath)

		if _, err := LoadConfigFile(confPath); err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("all sample configs must be valid", func(t *testing.T) {
		paths := []string{
			"../conf/upf.jsonc",
			"../ptf/config/upf.jsonc",
		}

		for _, path := range paths {
			_, err := LoadConfigFile(path)
			if err != nil {
				t.Errorf("config %v is not valid: %v", path, err)
			}
		}
	})
}

// TestJSONCKeepsStringContents pins the JSONC handling LoadConfigFile relies on to string context.
// A sweep for "//.*$" once also matched the "//" inside a string value and deleted the rest of the
// line -- in a configuration rendered on one line, as the bess-upf chart renders it, the rest of the
// file -- so the parse failed as "unexpected end of JSON input", pointing nowhere near the value that
// caused it (#1342). Each case is decoded the way LoadConfigFile decodes, and sets exactly one of
// want, the JSON it must decode to, and wantErr, when it must fail.
func TestJSONCKeepsStringContents(t *testing.T) {
	const aIsOne = `{"a":1}`

	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{
			name: "url in a string is not a comment",
			in:   `{"url":"https://example.org:9443/path","hostname":"upf"}`,
			want: `{"url":"https://example.org:9443/path","hostname":"upf"}`,
		},
		{
			name: "line comment outside a string is removed",
			in:   "{\"a\":1, // trailing\n\"b\":2}",
			want: `{"a":1,"b":2}`,
		},
		{
			name: "block comment outside a string is removed",
			in:   `{"a":/* note */1}`,
			want: aIsOne,
		},
		{
			name: "comment markers inside a string survive",
			in:   `{"a":"/* not a comment */","b":"// nor this"}`,
			want: `{"a":"/* not a comment */","b":"// nor this"}`,
		},
		{
			name: "a block comment opened by /*/ is not closed by its own slash",
			in:   `{"b":2}/*/ x */`,
			want: `{"b":2}`,
		},
		{
			name: "block comment as the last bytes",
			in:   `{"a":1} /* end */`,
			want: aIsOne,
		},
		{
			name: "block comment spanning lines",
			in:   "{\"c\":/* a\nb */3}",
			want: `{"c":3}`,
		},
		{
			name: "line comment at end of input with no newline",
			in:   `{"a":1} // end`,
			want: aIsOne,
		},
		{
			name: "escaped quote does not end the string",
			in:   `{"a":"say \"https://x\" ok"}`,
			want: `{"a":"say \"https://x\" ok"}`,
		},
		{
			name: "trailing comma",
			in:   `{"a":[1,2,],}`,
			want: `{"a":[1,2]}`,
		},
		{
			name:    "slash at end of input",
			in:      `{"a":1}/`,
			wantErr: true,
		},
		{
			name:    "unterminated block comment",
			in:      `{"a":1} /* trailing`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantErr == (tc.want != "") {
				t.Fatal("set exactly one of want and wantErr")
			}

			var got any

			data, err := hujson.Standardize([]byte(tc.in))
			if err == nil {
				err = json.Unmarshal(data, &got)
			}

			if tc.wantErr {
				if err == nil {
					t.Fatalf("decoded %q as %v, want an error", tc.in, got)
				}

				return
			}

			if err != nil {
				t.Fatalf("decoding %q: %v", tc.in, err)
			}

			var want any
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}

			if !reflect.DeepEqual(got, want) {
				t.Errorf("decoding %q\n got: %v\nwant: %v", tc.in, got, want)
			}
		})
	}
}

// TestLoadConfigFileWithURL is the end-to-end form: a config carrying a URL must
// parse. This is what the deployed UPF failed on.
func TestLoadConfigFileWithURL(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/upf.jsonc"
	body := `{"mode":"af_packet","log_level":"info","max_req_retries":5,"resp_timeout":"2s","read_timeout":15,` +
		`"li":{"x3_sockaddr":"/pod-share/li_x3","cert":"/c","key":"/k","ca_cert":"/ca",` +
		`"ne_id":"upf-1","admf_url":"https://10.0.0.1:9443/X1/ADMF","admf_id":"admf-id",` +
		`"x1_listen":"0.0.0.0:8443","tf_id":"smf-1"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	conf, err := LoadConfigFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFile: %v", err)
	}
	if conf.Li == nil || conf.Li.AdmfURL != "https://10.0.0.1:9443/X1/ADMF" {
		t.Errorf("admf_url not parsed: %+v", conf.Li)
	}
}

// TestLoadConfigFileWithDoubleSlashInAString is the end-to-end form: a setting whose value
// holds "//" -- here a socket path with a doubled separator, which the kernel accepts -- must
// load as written, on one line or several.
func TestLoadConfigFileWithDoubleSlashInAString(t *testing.T) {
	for name, body := range map[string]string{
		"one line":      `{"mode":"af_packet","notify_sockaddr":"/pod-share//notifycp","cpiface":{"dnn":"internet"}}`,
		"several lines": "{\n  \"mode\": \"af_packet\",\n  \"notify_sockaddr\": \"/pod-share//notifycp\", // where the agent listens\n  \"cpiface\": {\"dnn\": \"internet\"}\n}",
	} {
		t.Run(name, func(t *testing.T) {
			confPath := t.TempDir() + "/conf.jsonc"
			mustWriteStringToDisk(body, confPath)

			conf, err := LoadConfigFile(confPath)
			if err != nil {
				t.Fatalf("a config holding \"//\" in a string did not load: %v", err)
			}

			if conf.NotifySockAddr != "/pod-share//notifycp" {
				t.Errorf("notify_sockaddr = %q, want %q", conf.NotifySockAddr, "/pod-share//notifycp")
			}

			if conf.CPIface.Dnn != dnnInternet {
				t.Errorf("cpiface.dnn = %q, want %q: the setting after the string was lost", conf.CPIface.Dnn, dnnInternet)
			}
		})
	}
}

// An unterminated block comment is a broken file, and loading it must say so. Treating it as running
// to the end of input would load {"mode":"af_packet"} /* ... and silently drop whatever followed.
func TestLoadConfigFileRefusesAnUnterminatedBlockComment(t *testing.T) {
	confPath := t.TempDir() + "/conf.jsonc"
	mustWriteStringToDisk(`{"mode":"af_packet"} /* trailing`, confPath)

	if _, err := LoadConfigFile(confPath); err == nil {
		t.Error("a config ending in an unterminated block comment loaded")
	}
}

// Usage reporting measures with the flow-measure modules, so it is refused without them.
func TestLoadConfigFileChecksUsageReporting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra string
		valid bool
	}{
		{"with measure_flow", `"measure_flow": true, "enable_usage_reporting": true`, true},
		{"with a poll interval", `"measure_flow": true, "enable_usage_reporting": true, "urr_poll_interval": "2s"`, true},
		{"without measure_flow", `"enable_usage_reporting": true`, false},
		{"with an invalid poll interval", `"measure_flow": true, "enable_usage_reporting": true, "urr_poll_interval": "soon"`, false},
		{"with a zero poll interval", `"measure_flow": true, "enable_usage_reporting": true, "urr_poll_interval": "0s"`, false},
		{"with a poll interval under a second", `"measure_flow": true, "enable_usage_reporting": true, "urr_poll_interval": "500ms"`, false},
		{"off, with an invalid poll interval", `"urr_poll_interval": "soon"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			confPath := t.TempDir() + "/conf.jsonc"
			mustWriteStringToDisk(`{"mode": "dpdk", `+tc.extra+`}`, confPath)

			_, err := LoadConfigFile(confPath)
			if tc.valid && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !tc.valid && err == nil {
				t.Fatal("the configuration was accepted")
			}
		})
	}
}
