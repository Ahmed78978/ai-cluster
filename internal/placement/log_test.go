package placement

import (
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestLayerAssignments(t *testing.T) {
	var out bytes.Buffer
	log := New(&out)
	lines := []string{
		"0.00.100.000 D load_tensors: layer   0 assigned to device RPC",
		"0, is_swa = 0\r\n",
		"load_tensors: layer   1 assigned to device RPC0, is_swa = 0\n",
		"0.00.100.102 D load_tensors: layer   4 assigned to device RPC1, is_swa = 0\n",
		"0.00.100.103 D load_tensors: layer   4 assigned to device RPC1, is_swa = 0\n",
		"\x1b[33m0.00.100.104 D load_tensors: layer   6 assigned to device RPC10, is_swa = 1\x1b[0m\n",
		"0.00.100.105 D load_tensors: RPC0[127.0.0.1:55642] model buffer size = 10.41 MiB\n",
		"0.00.100.106 D llama_kv_cache: layer   0: dev = RPC0\n",
		"0.00.100.107 W a runtime warning\n",
		"0.00.100.108 I srv  server_run_i: model loaded\n",
		"0.00.100.109 D load_tensors: layer  99 assigned to device RPC1, is_swa = 0\n",
	}
	for _, line := range lines {
		if n, err := io.WriteString(log, line); n != len(line) || err != nil {
			t.Fatalf("Write returned %d, %v", n, err)
		}
	}

	want := map[string]int{"RPC0": 2, "RPC1": 1, "RPC10": 1}
	if got := log.Counts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("layer placements = %v, want %v", got, want)
	}
	if !strings.Contains(out.String(), "a runtime warning") || !strings.Contains(out.String(), "model loaded") {
		t.Fatalf("ordinary diagnostics were lost: %q", out.String())
	}
	if strings.Contains(out.String(), "assigned") || strings.Contains(out.String(), "model buffer") || strings.Contains(out.String(), "kv_cache") {
		t.Fatalf("debug output was not filtered: %q", out.String())
	}
}
