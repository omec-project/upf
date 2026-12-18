// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// The agent and the pipeline it programs ship in different images, and the agent hardcodes
// what the LI tee in the pipeline is: the forward-and-duplicate values executeFAR splits on,
// the width of the tag the shipper strips, and the names of the modules the loss monitor
// reads. Nothing builds one against the other, and conf/closed_loop.bess is loaded by no
// test, so both pipelines are held here to the text the agent relies on: the names, and the
// wiring of the tee's gates, the queue and the tag. A renamed tee would otherwise silence the
// loss monitor, and a disconnected gate or an undrained queue would lose copies or the
// subscriber's own packets, without failing anything. It is text, not a loaded pipeline: what
// BESS makes of it is checked only on a real datapath.
func TestEveryPipelineCarriesTheTeeTheAgentProgrammes(t *testing.T) {
	for _, file := range []string{"../conf/up4.bess", "../conf/closed_loop.bess"} {
		conf, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		for _, line := range []string{
			// The values setFwdActionValue writes.
			fmt.Sprintf("\nfarForwardDAndDuplicateAction = %d\n", farForwardDAndDuplicate),
			fmt.Sprintf("\nfarForwardUAndDuplicateAction = %d\n", farForwardUAndDuplicate),
			fmt.Sprintf("\nfarForwardUEncapAndDuplicateAction = %d\n", farForwardUEncapAndDuplicate),
			// executeFAR splits on the attribute the agent writes them to, which farLookup
			// carries as its seventh value; each value has a gate into a tee.
			"\nexecuteFAR::Split(size=1, attribute='fwd_action')\n",
			"\nexecuteFAR:farForwardDAndDuplicateAction \\\n",
			"\nexecuteFAR:farForwardUAndDuplicateAction \\\n",
			"\nexecuteFAR:farForwardUEncapAndDuplicateAction -> liEncapU\n",
			// The tag the shipper reads in front of each copy, F-SEID first and the PDR the
			// packet matched last, and the strip that takes it off the subscriber's original
			// again.
			fmt.Sprintf("\nLI_TAG_FSEID_BYTES = %d\n", fseidTagLen),
			fmt.Sprintf("\nLI_TAG_ACTION_BYTES = %d\n", actionTagLen),
			fmt.Sprintf("\nLI_TAG_PDR_BYTES = %d\n", pdrTagLen),
			// The PDR ID is pdrLookup's, written at the width the tag reads.
			fmt.Sprintf("values=[{'attr_name':'pdr_id', 'num_bytes':%d}, \\\n", pdrTagLen),
			"\nLI_TAG_BYTES = LI_TAG_FSEID_BYTES + LI_TAG_ACTION_BYTES + LI_TAG_PDR_BYTES\n",
			"    -> liEncapD::GenericEncap(fields=[{'size': LI_TAG_FSEID_BYTES, 'attribute': 'fseid'}, {'size': LI_TAG_ACTION_BYTES, 'attribute': 'fwd_action'}, {'size': LI_TAG_PDR_BYTES, 'attribute': 'pdr_id'}]) \\\n",
			"    -> liEncapU::GenericEncap(fields=[{'size': LI_TAG_FSEID_BYTES, 'attribute': 'fseid'}, {'size': LI_TAG_ACTION_BYTES, 'attribute': 'fwd_action'}, {'size': LI_TAG_PDR_BYTES, 'attribute': 'pdr_id'}]) \\\n",
			// The modules the loss monitor reads, by the names it reads them under, and wired as
			// it reads them: each tee's gate 0 carries the original on, gate 1 the copy into the
			// queue in front of the egress port.
			"\n" + liQueueModule + "::Queue(",
			// A queue with no task is never drained, so no copy would reach the egress port.
			"\n" + liQueueModule + ".attach_task(wid=0)\n",
			"\n    -> " + liTeeModules[0] + "::Replicate(gates=[0, 1])\n",
			"\n    -> " + liTeeModules[1] + "::Replicate(gates=[0, 1])\n",
			"\n" + liTeeModules[0] + ":0 -> liStripD::GenericDecap(bytes=LI_TAG_BYTES) -> dlForwardTail\n",
			"\n" + liTeeModules[1] + ":0 -> liStripU::GenericDecap(bytes=LI_TAG_BYTES) -> ulForwardTail\n",
			"\n" + liTeeModules[0] + ":1 -> liMerge\n",
			"\n" + liTeeModules[1] + ":1 -> liMerge\n",
			"\nliMerge::Merge() -> " + liQueueModule + " -> liX3out::PortOut(port='" + liX3Port + "')\n",
			"\n" + liX3Port + " = UnixSocketPort(name='" + liX3Port + "', ",
		} {
			if !strings.Contains(string(conf), line) {
				t.Errorf("%s lacks %q", file, strings.TrimSpace(line))
			}
		}

		// farLookup's values are written positionally, so fwd_action must be the seventh and
		// last of them. Only the count and the last value are pinned, not the order of the rest.
		lookup := string(conf)
		start := strings.Index(lookup, "\nfarLookup::ExactMatch(")
		if start < 0 {
			t.Errorf("%s declares no farLookup", file)
			continue
		}
		lookup = lookup[start:]
		values := lookup[strings.Index(lookup, "values=[")+len("values=["):]
		values = values[:strings.Index(values, "}]")+1]
		if n := strings.Count(values, "'attr_name'"); n != 7 ||
			!strings.HasSuffix(values, "{'attr_name':'fwd_action', 'num_bytes':1}") {
			t.Errorf("%s: farLookup has %d values ending %q, want seven ending with fwd_action of one byte",
				file, n, values[max(0, len(values)-45):])
		}
	}
}
