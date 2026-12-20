package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTopGPUProcesses(t *testing.T) {
	gpus, err := parseGPUs("0, GPU, 24576, 15000, 50, 35, 20, GPU-a\n1, GPU, 24576, 100, 0, 35, 20, GPU-b")
	if err != nil {
		t.Fatal(err)
	}
	addGPUProcesses(gpus, []byte(`<nvidia_smi_log>
		<gpu><uuid>GPU-b</uuid><processes>
			<process_info><pid>N/A</pid><process_name>C:\bin\graphics-renderer.exe</process_name><used_memory>80 MiB</used_memory></process_info>
		</processes></gpu>
		<gpu><uuid>GPU-a</uuid><processes>
			<process_info><pid>0</pid><process_name>other</process_name><used_memory>999 MiB</used_memory></process_info>
			<process_info><pid>0</pid><process_name>/private/env/python --secret</process_name><used_memory>12000 MiB</used_memory></process_info>
			<process_info><pid>0</pid><process_name>invalid</process_name><used_memory>N/A</used_memory></process_info>
		</processes></gpu>
	</nvidia_smi_log>`))
	for i, want := range []GPUProcess{{Name: "python", MemoryUsed: 12000}, {Name: "graphics-rende…", MemoryUsed: 80}} {
		if got := gpus[i].TopProcess; got == nil || *got != want || gpus[i].NoProcesses {
			t.Errorf("GPU %d: got %+v, want %+v", i, got, want)
		}
	}
	data, err := json.Marshal(gpus)
	if err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []string{"GPU-a", "other", "pid", "/private", "secret"} {
		if strings.Contains(string(data), hidden) {
			t.Errorf("unnecessary process data in snapshot: %s", data)
		}
	}
}

func TestGPUProcessAvailability(t *testing.T) {
	for _, tc := range []struct {
		processes string
		empty     bool
	}{
		{"<processes>\n  </processes>", true},
		{"<processes>N/A</processes>", false},
		{"<processes><process_info><used_memory>N/A</used_memory></process_info></processes>", false},
		{"<processes>", false},
		{"", false},
	} {
		gpus := []GPU{{uuid: "GPU-a"}, {uuid: "GPU-b"}}
		addGPUProcesses(gpus, []byte("<log><gpu><uuid>GPU-a</uuid>"+tc.processes+"</gpu></log>"))
		if gpus[0].NoProcesses != tc.empty || gpus[0].TopProcess != nil || gpus[1].NoProcesses || gpus[1].TopProcess != nil {
			t.Errorf("unexpected result for %q: %+v", tc.processes, gpus)
		}
	}
}

func TestGPUProcessQuery(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process identity uses Linux /proc")
	}
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  --query-gpu=*,uuid) echo '0, Test, 16384, 512, 12, 30, 25, GPU-test' ;;
  -q) [ "$2" = "-x" ] && [ -z "$FAIL_PROCESSES" ] || exit 1
      echo '<log><gpu><uuid>GPU-test</uuid><processes>
        <process_info><pid>%d</pid><used_memory>300 MiB</used_memory></process_info>
      </processes></gpu></log>' ;;
  *) exit 1 ;;
esac
`, os.Getpid())
	if err := os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("FAIL_PROCESSES", "")
	gpus, err := queryGPUs(context.Background())
	if err != nil || len(gpus) != 1 {
		t.Fatalf("GPU query: %+v %v", gpus, err)
	}
	if p := gpus[0].TopProcess; p == nil || p.User != account.Username || p.Name == "" || p.MemoryUsed != 300 {
		t.Fatalf("wrong process identity or memory: %+v", p)
	}
	t.Setenv("FAIL_PROCESSES", "1")
	gpus, err = queryGPUs(context.Background())
	if err != nil || len(gpus) != 1 || gpus[0].TopProcess != nil || gpus[0].NoProcesses || gpus[0].MemoryUsed == nil || *gpus[0].MemoryUsed != 512 {
		t.Fatalf("process query failure affected GPU metrics: %+v %v", gpus, err)
	}
}
