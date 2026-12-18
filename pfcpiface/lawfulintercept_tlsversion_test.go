// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"crypto/tls"
	"testing"
)

// The floor the configuration asks for is the one the LI connections run on. One the element
// cannot read takes util's default, TLS 1.3, which is what its refusal is reported on.
func TestTheTLSFloorReachesTheLICredentials(t *testing.T) {
	dir := t.TempDir()
	caPath, caCert, caKey := liCA(t, dir)
	cert, key := liLeaf(t, dir, caCert, caKey, "NE", testNEID)

	for _, tc := range []struct {
		floor string
		want  uint16
	}{
		{"", tls.VersionTLS13},
		{"1.3", tls.VersionTLS13},
		{"1.2", tls.VersionTLS12},
		{"TLSv1.2", tls.VersionTLS12},
		{"1.1", tls.VersionTLS13},
	} {
		mat, err := loadLIMaterial(&LiConfig{Cert: cert, Key: key, CACert: caPath, TLSMinVersion: tc.floor})
		if err != nil {
			t.Fatalf("tls_min_version %q: %v", tc.floor, err)
		}
		if got := mat.ServerTLS().MinVersion; got != tc.want {
			t.Errorf("tls_min_version %q: server floor %#04x, want %#04x", tc.floor, got, tc.want)
		}
		if got := mat.ClientTLS().MinVersion; got != tc.want {
			t.Errorf("tls_min_version %q: client floor %#04x, want %#04x", tc.floor, got, tc.want)
		}
	}
}

// tls_min_version is a key of the li object: the strict decode refuses one it does not model,
// which stops interception. It is carried as written; whether it names a TLS version is
// validateLiConfig's to judge.
func TestTLSMinVersionInTheJSONConfig(t *testing.T) {
	path := t.TempDir() + "/conf.jsonc"
	mustWriteStringToDisk(`{
		"mode": "dpdk",
		"li": {
			"x3_sockaddr": "/pod-share/x3",
			"cert": "/li/upf.crt",
			"key": "/li/upf.key",
			"ca_cert": "/li/ca.crt",
			"x1_listen": ":8443",
			"tf_id": "smf-1",
			"ne_id": "upf-1",
			"tls_min_version": "1.2"
		}
	}`, path)

	conf, err := LoadConfigFile(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if conf.Li == nil || conf.Li.blockErr != nil {
		t.Fatalf("the li object was refused: %+v", conf.Li)
	}
	if conf.Li.TLSMinVersion != "1.2" {
		t.Errorf("tls_min_version = %q, want \"1.2\"", conf.Li.TLSMinVersion)
	}
	if err := validateLiConfig(conf.Li); err != nil {
		t.Errorf("validateLiConfig refused tls_min_version \"1.2\": %v", err)
	}
}
