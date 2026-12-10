package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Runtime contains the installed llama.cpp binaries and their backend libraries.
type Runtime struct {
	Dir      string
	CacheDir string
}

type ModelOptions struct {
	Path        string
	Context     int
	RPC         []string
	TensorSplit []float64
	Devices     []string
	GPULayers   int // -2 for all layers, -1 for auto, or a nonnegative limit.
	Verbose     bool
}

var deviceName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// RPC starts an RPC worker on IPv4 loopback. An empty device lets the runtime
// pick its available accelerators or fall back to CPU.
func (r Runtime) RPC(ctx context.Context, stdout, stderr io.Writer, device string) (*Process, error) {
	if device != "" && !deviceName.MatchString(device) {
		return nil, fmt.Errorf("invalid RPC device %q", device)
	}
	path, err := r.executable("ggml-rpc-server", "rpc-server")
	if err != nil {
		return nil, err
	}
	args := []string{}
	if device != "" {
		args = append(args, "--device", device)
	}
	if r.CacheDir != "" {
		if err := os.MkdirAll(r.CacheDir, 0700); err != nil {
			return nil, fmt.Errorf("create RPC model cache: %w", err)
		}
		args = append(args, "--cache")
		return startRuntime(ctx, path, args, stdout, stderr, "LLAMA_CACHE="+r.CacheDir)
	}
	return startRuntime(ctx, path, args, stdout, stderr)
}

// Model starts one llama-server configured for layer splitting.
func (r Runtime) Model(ctx context.Context, stdout, stderr io.Writer, opt ModelOptions) (*Process, error) {
	args, err := modelArgs(opt)
	if err != nil {
		return nil, err
	}
	path, err := r.executable("llama-server")
	if err != nil {
		return nil, err
	}
	return startRuntime(ctx, path, args, stdout, stderr)
}

func modelArgs(opt ModelOptions) ([]string, error) {
	if opt.Path == "" {
		return nil, errors.New("model file path is required")
	}
	modelPath, err := filepath.Abs(opt.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve model path: %w", err)
	}
	file, err := os.Stat(modelPath)
	if err != nil {
		return nil, fmt.Errorf("open model: %w", err)
	}
	if !file.Mode().IsRegular() {
		return nil, errors.New("model path must point to a regular file")
	}
	if opt.Context < 0 {
		return nil, errors.New("context size cannot be negative")
	}
	if opt.Context == 0 {
		opt.Context = 4096
	}
	layers := strconv.Itoa(opt.GPULayers)
	switch opt.GPULayers {
	case -2:
		layers = "all"
	case -1:
		layers = "auto"
	}
	if opt.GPULayers < -2 {
		return nil, errors.New("invalid GPU layer count")
	}
	if len(opt.RPC) > 0 && opt.GPULayers == 0 {
		return nil, errors.New("distributed inference requires GPU layer offload")
	}
	rpc, err := rpcArgs(opt.RPC)
	if err != nil {
		return nil, err
	}
	args := append(rpc, "--model", modelPath, "--ctx-size", strconv.Itoa(opt.Context),
		"--split-mode", "layer", "--gpu-layers", layers, "--no-ui",
		"--cors-origins", "localhost", "--no-cors-credentials")
	if opt.GPULayers != -1 {
		args = append(args, "--fit", "off")
	}
	if opt.Verbose {
		args = append(args, "--log-verbosity", "5")
	}
	if len(opt.Devices) > 0 {
		seen := make(map[string]bool, len(opt.Devices))
		for _, name := range opt.Devices {
			if !deviceName.MatchString(name) || seen[name] {
				return nil, fmt.Errorf("invalid or duplicate model device %q", name)
			}
			seen[name] = true
		}
		args = append(args, "--device", strings.Join(opt.Devices, ","))
	}
	if len(opt.TensorSplit) > 0 {
		if len(opt.TensorSplit) != len(opt.Devices) {
			return nil, errors.New("tensor split requires one share per explicitly selected device")
		}
		ratios := make([]string, 0, len(opt.TensorSplit))
		for _, ratio := range opt.TensorSplit {
			// llama.cpp stores each share as float32.
			if !(float32(ratio) > 0) || math.IsInf(float64(float32(ratio)), 0) {
				return nil, errors.New("tensor split shares must be finite positive numbers")
			}
			ratios = append(ratios, strconv.FormatFloat(ratio, 'g', -1, 32))
		}
		args = append(args, "--tensor-split", strings.Join(ratios, ","))
	}
	return args, nil
}

func rpcArgs(endpoints []string) ([]string, error) {
	if len(endpoints) == 0 {
		return nil, nil
	}
	seen := make(map[uint64]bool, len(endpoints))
	for _, addr := range endpoints {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host != loopback {
			return nil, fmt.Errorf("RPC endpoint %q must use an IPv4 loopback tunnel", addr)
		}
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 || seen[number] {
			return nil, fmt.Errorf("invalid or duplicate RPC endpoint %q", addr)
		}
		seen[number] = true
	}
	return []string{"--rpc", strings.Join(endpoints, ",")}, nil
}

// DeviceInfo describes how the runtime identifies a GPU. For RPC devices,
// Description is the supplied local tunnel endpoint.
type DeviceInfo struct {
	Name, Description string
	TotalMiB, FreeMiB int64
}

// DeviceDetails discovers local and optional RPC devices.
func (r Runtime) DeviceDetails(ctx context.Context, rpc []string) ([]DeviceInfo, error) {
	path, err := r.executable("llama-server")
	if err != nil {
		return nil, err
	}
	args, err := rpcArgs(rpc)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := runtimeCommand(probe, path, append(args, "--list-devices")).CombinedOutput()
	if err != nil {
		if probe.Err() != nil {
			return nil, fmt.Errorf("list runtime devices: %w", probe.Err())
		}
		return nil, fmt.Errorf("list runtime devices: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return parseDevices(string(out))
}

// Devices lists names accepted by the model's --device argument.
func (r Runtime) Devices(ctx context.Context, rpc []string) ([]string, error) {
	devices, err := r.DeviceDetails(ctx, rpc)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(devices))
	for _, device := range devices {
		names = append(names, device.Name)
	}
	return names, nil
}

// RPCDevices lists the available local GPU names for an RPC worker.
func (r Runtime) RPCDevices(ctx context.Context) ([]string, error) {
	return r.Devices(ctx, nil)
}

var deviceLine = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_]{0,63}): (.+) \((\d+) MiB, (\d+) MiB free\)$`)

func parseDevices(out string) ([]DeviceInfo, error) {
	var found bool
	devices := make([]DeviceInfo, 0)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "Available devices:" {
			found = true
			continue
		}
		if !found {
			continue
		}
		match := deviceLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		total, totalErr := strconv.ParseInt(match[3], 10, 64)
		free, freeErr := strconv.ParseInt(match[4], 10, 64)
		if totalErr != nil || freeErr != nil {
			return nil, fmt.Errorf("invalid memory reported for runtime device %q", match[1])
		}
		devices = append(devices, DeviceInfo{Name: match[1], Description: match[2], TotalMiB: total, FreeMiB: free})
	}
	if !found {
		return nil, errors.New("runtime did not report a device list")
	}
	return devices, nil
}

func (r Runtime) executable(names ...string) (string, error) {
	if r.Dir == "" {
		return "", errors.New("llama.cpp runtime directory is required")
	}
	dir, err := filepath.Abs(r.Dir)
	if err != nil {
		return "", fmt.Errorf("resolve runtime directory: %w", err)
	}
	for _, name := range names {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		path := filepath.Join(dir, name)
		file, err := os.Stat(path)
		if err == nil && file.Mode().IsRegular() {
			return path, nil
		}
	}
	return "", fmt.Errorf("runtime executable %s not found in %s", strings.Join(names, " or "), dir)
}

func startRuntime(ctx context.Context, path string, args []string, stdout, stderr io.Writer, env ...string) (*Process, error) {
	// The upstream binaries require a nonzero port and bind their own sockets.
	listener, err := net.Listen("tcp4", loopback+":0")
	if err != nil {
		return nil, fmt.Errorf("allocate runtime port: %w", err)
	}
	addr := listener.Addr().String()
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	cmd := runtimeCommand(ctx, path, append(args, "--host", loopback, "--port", port))
	cmd.Env = append(cmd.Env, env...)
	if err := listener.Close(); err != nil {
		return nil, fmt.Errorf("release runtime port: %w", err)
	}
	return startProcess(cmd, addr, stdout, stderr)
}

func runtimeCommand(ctx context.Context, path string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = filepath.Dir(path)
	cmd.WaitDelay = 2 * time.Second
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		name = strings.ToUpper(name)
		if strings.HasPrefix(name, "LLAMA_ARG_") || name == "LLAMA_API_KEY" {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	if runtime.GOOS == "linux" {
		libraries := cmd.Dir
		if inherited := os.Getenv("LD_LIBRARY_PATH"); inherited != "" {
			libraries += string(os.PathListSeparator) + inherited
		}
		cmd.Env = append(cmd.Env, "LD_LIBRARY_PATH="+libraries)
	}
	// RPC traffic must stay within the coordinator's local TCP tunnels.
	cmd.Env = append(cmd.Env, "GGML_RPC_NO_RDMA=1", "GGML_RPC_NO_COMM=1")
	backgroundCommand(cmd)
	return cmd
}
