package engine

import (
	"context"
	"encoding/csv"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
)

type GPU struct {
	Index                      int
	Name                       string
	TotalMiB, FreeMiB, UsedMiB int64
	Utilization                int
}

type Stats struct {
	OS                      string
	CPUs                    int
	CPUPercent              float64
	RAMTotalMiB, RAMFreeMiB int64
	GPUs                    []GPU
}

// Measure reads local resource availability. A missing NVIDIA utility leaves
// GPUs empty, and unavailable individual GPU counters are represented by -1.
func Measure(ctx context.Context) Stats {
	stats := Stats{OS: runtime.GOOS, CPUs: runtime.NumCPU(), GPUs: []GPU{}}
	if memory, err := mem.VirtualMemoryWithContext(ctx); err == nil {
		const bytesPerMiB = 1024 * 1024
		stats.RAMTotalMiB = int64(memory.Total / bytesPerMiB)
		stats.RAMFreeMiB = int64(memory.Available / bytesPerMiB)
	}
	if used, err := cpu.PercentWithContext(ctx, 200*time.Millisecond, false); err == nil && len(used) > 0 {
		stats.CPUPercent = used[0]
	}
	if gpus := measureGPUs(ctx); gpus != nil {
		stats.GPUs = gpus
	}
	return stats
}

func measureGPUs(ctx context.Context) []GPU {
	path, err := exec.LookPath("nvidia-smi")
	if err != nil {
		return nil
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, path,
		"--query-gpu=index,name,memory.total,memory.free,memory.used,utilization.gpu",
		"--format=csv,noheader,nounits")
	cmd.WaitDelay = 500 * time.Millisecond
	backgroundCommand(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parseGPUs(string(out))
}

func parseGPUs(out string) []GPU {
	reader := csv.NewReader(strings.NewReader(out))
	reader.FieldsPerRecord = 6
	reader.TrimLeadingSpace = true
	var gpus []GPU
	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			continue
		}
		index := counter(row[0])
		name := strings.TrimSpace(row[1])
		if index < 0 || index > 65535 || name == "" {
			continue
		}
		utilization := counter(row[5])
		if utilization > 100 {
			utilization = -1
		}
		gpus = append(gpus, GPU{
			Index: int(index), Name: name,
			TotalMiB: counter(row[2]), FreeMiB: counter(row[3]), UsedMiB: counter(row[4]),
			Utilization: int(utilization),
		})
	}
	return gpus
}

func counter(raw string) int64 {
	number, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || number < 0 {
		return -1
	}
	return number
}
