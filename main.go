package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"aicluster/internal/link"
	"aicluster/internal/workerupdate"
)

var version = "0.1.5"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "aicluster:", err)
		os.Exit(1)
	}
}

func usage(out io.Writer) {
	fmt.Fprintln(out, `Usage: aicluster [--config controller.json] COMMAND [options]

  init [--relay wss://relay.example.com]             Create controller identity
  pair NAME --direct https://WORKER:7443             Add a worker and write its pairing file
  enroll --listen IPv4:PORT --invite FILE            Open an authorized LAN enrollment window
  enroll-remote --worker NAME --invite FILE          Invite one remote PC through the relay
  status [--details]                                 Check ready workers and machine resources
  pin NAME MODEL.gguf --on NAME                      Save a whole-model placement
  pin NAME MODEL.gguf --workers NAME1,NAME2            Save a split placement
  run MODEL.gguf|ALIAS [--on NAME]                    Start chat on the selected machine
  run MODEL.gguf --mode split --workers NAME1,NAME2    Split a model across selected workers
  run MODEL.gguf --prompt TEXT                        Generate one response
  run MODEL.gguf --serve PORT                         Serve an API on your PC at 127.0.0.1:PORT
  stop --on NAME                                     Stop a model on the selected worker
  update --on NAME RELEASE_ARCHIVE                    Update a managed worker and confirm restart
  relay-config [--url wss://HOST[:PORT][/prefix]]     Show or set the relay URL
  relay-key --out FILE                               Export the private relay token
  relay --token-file FILE [--cert FILE --key FILE]     Run the optional relay
  worker --config FILE --runtime DIR --data DIR       Run a paired worker
  version                                            Print version

Use 'aicluster COMMAND --help' for flags.`)
}

func cli(ctx context.Context, args []string) error {
	global := flag.NewFlagSet("aicluster", flag.ContinueOnError)
	configPath := global.String("config", defaultConfigPath(), "controller identity and saved assignments")
	global.Usage = func() { usage(global.Output()) }
	if err := global.Parse(args); err != nil {
		return err
	}
	args = global.Args()
	if len(args) == 0 {
		usage(os.Stdout)
		return nil
	}
	command := args[0]
	if command == "help" {
		usage(os.Stdout)
		return nil
	}
	if command == "version" {
		fmt.Println(version)
		return nil
	}
	flags := flag.NewFlagSet("aicluster "+command, flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(), "Options for aicluster %s\n", command)
		flags.PrintDefaults()
	}
	args = args[1:]
	switch command {
	case "init":
		relayURL := flags.String("relay", "", "HTTPS WebSocket relay URL, e.g. wss://relay.example.com")
		if err := parse(flags, args); err != nil {
			return err
		}
		if err := initController(*configPath, *relayURL); err != nil {
			return err
		}
		fmt.Println("Controller config:", *configPath)
		return nil
	case "pair":
		direct := flags.String("direct", "", "worker LAN URL, e.g. https://192.168.1.10:7443")
		listen := flags.String("listen", "0.0.0.0:7443", "worker listen address; use empty for relay only")
		out := flags.String("out", "", "pairing file destination, default NAME.json")
		devices := flags.String("devices", "", "optional allowed runtime devices, e.g. Vulkan1,Vulkan2 or CPU")
		first, remaining := leadingArguments(args, 1)
		if err := flags.Parse(remaining); err != nil {
			return err
		}
		words := append(first, flags.Args()...)
		if len(words) != 1 {
			return errors.New("pair requires one worker name")
		}
		if *out == "" {
			if !namePattern.MatchString(words[0]) {
				return errors.New("invalid worker name")
			}
			*out = words[0] + ".json"
		}
		listenSet := false
		flags.Visit(func(f *flag.Flag) { listenSet = listenSet || f.Name == "listen" })
		if *direct == "" && !listenSet {
			*listen = ""
		}
		var allowed []string
		if *devices != "" {
			allowed = strings.Split(*devices, ",")
		}
		if err := withControllerWrite(*configPath, func() error {
			return pair(*configPath, words[0], *direct, *out, *listen, allowed)
		}); err != nil {
			return err
		}
		fmt.Println("Private pairing file:", *out)
		return nil
	case "enroll":
		listen := flags.String("listen", "", "private controller IPv4 address and enrollment port")
		invite := flags.String("invite", "", "new private enrollment invitation JSON file")
		ttl := flags.Duration("ttl", 2*time.Hour, "enrollment window duration, up to 24 hours")
		maxWorkers := flags.Int("max-workers", 16, "maximum new workers in this invitation, from 1 to 64")
		if err := parse(flags, args); err != nil {
			return err
		}
		return serveEnrollment(ctx, *configPath, *listen, *invite, *ttl, *maxWorkers, os.Stdout)
	case "enroll-remote":
		name := flags.String("worker", "", "exact Windows computer name to enroll")
		invite := flags.String("invite", "", "new private single-worker invitation JSON file")
		ttl := flags.Duration("ttl", 10*time.Minute, "invitation lifetime, up to 30 minutes")
		if err := parse(flags, args); err != nil {
			return err
		}
		return serveRemoteInvitation(ctx, *configPath, *name, *invite, *ttl, os.Stdout)
	case "status":
		details := flags.Bool("details", false, "show live hardware, connection and model details")
		if err := parse(flags, args); err != nil {
			return err
		}
		var config controllerConfig
		if err := loadConfig(*configPath, &config); err != nil {
			return err
		}
		found, err := discover(ctx, config, nil, *details)
		if err != nil {
			return err
		}
		defer closeWorkers(found)
		printStatus(found, *details)
		return nil
	case "pin":
		on := flags.String("on", "", "assign the whole model to this named worker")
		workers := flags.String("workers", "", "comma-separated worker names for a split model")
		first, remaining := leadingArguments(args, 2)
		if err := flags.Parse(remaining); err != nil {
			return err
		}
		return withControllerWrite(*configPath, func() error {
			return pin(*configPath, append(first, flags.Args()...), *on, *workers)
		})
	case "run":
		return runCommand(ctx, *configPath, flags, args)
	case "stop":
		name := flags.String("on", "", "worker running the whole model")
		if err := parse(flags, args); err != nil {
			return err
		}
		if *name == "" {
			return errors.New("stop requires --on WORKER")
		}
		var config controllerConfig
		if err := loadConfig(*configPath, &config); err != nil {
			return err
		}
		workers, err := discover(ctx, config, []string{*name}, false)
		if err != nil {
			return err
		}
		defer closeWorkers(workers)
		if workers[0].Err != nil {
			return workers[0].Err
		}
		if err := postRemote(ctx, workers[0], "/v1/model/stop", struct{}{}); err != nil {
			return err
		}
		fmt.Println("Stopped model on", *name)
		return nil
	case "update":
		name := flags.String("on", "", "name of the worker to update")
		timeout := flags.Duration("timeout", 5*time.Minute, "upload and restart confirmation timeout")
		first, remaining := leadingArguments(args, 1)
		if err := flags.Parse(remaining); err != nil {
			return err
		}
		words := append(first, flags.Args()...)
		if *name == "" || len(words) != 1 {
			return errors.New("update requires --on WORKER and one release archive for its OS")
		}
		var config controllerConfig
		if err := loadConfig(*configPath, &config); err != nil {
			return err
		}
		return pushUpdate(ctx, config, *name, words[0], *timeout)
	case "worker":
		workerPath := flags.String("config", "", "private worker pairing file")
		runtime := flags.String("runtime", defaultRuntime(), "directory containing the inference engine")
		data := flags.String("data", "worker-data", "directory for model cache and service logs")
		service := flags.Bool("service", false, "run under Windows Service Control Manager")
		managed := flags.Bool("managed", false, "supervise the worker and enable approved remote updates")
		child := flags.Bool("update-child", false, "run as a supervised worker process")
		ready := flags.String("update-ready", "", "supervisor readiness file")
		if err := parse(flags, args); err != nil {
			return err
		}
		if *workerPath == "" {
			return errors.New("worker requires --config PAIRING_FILE")
		}
		if *child != (*ready != "") || (*child && (*managed || *service)) {
			return errors.New("invalid worker supervision flags")
		}
		run := func(ctx context.Context) error {
			if !*managed {
				return runWorker(ctx, *workerPath, *runtime, *data, *ready)
			}
			var config workerConfig
			if err := loadConfig(*workerPath, &config); err != nil {
				return err
			}
			executable, err := os.Executable()
			if err != nil {
				return err
			}
			store := workerupdate.Store{Dir: filepath.Join(*data, "updates"), CA: config.Identity.CA, Worker: config.ID}
			return store.Supervise(ctx, executable, version, *workerPath, *runtime, *data, os.Stderr, os.Stderr)
		}
		if *service {
			return platformService(*data, run)
		}
		return run(ctx)
	case "relay-config":
		relayURL := flags.String("url", "", "relay URL, e.g. wss://relay.example.com or ws://127.0.0.1:7444 for a local rehearsal")
		if err := parse(flags, args); err != nil {
			return err
		}
		if *relayURL == "" {
			return configureRelay(*configPath, "", os.Stdout)
		}
		return withControllerWrite(*configPath, func() error {
			return configureRelay(*configPath, *relayURL, os.Stdout)
		})
	case "relay-key":
		out := flags.String("out", "relay.key", "destination for relay token")
		if err := parse(flags, args); err != nil {
			return err
		}
		var config controllerConfig
		if err := loadConfig(*configPath, &config); err != nil {
			return err
		}
		if config.Relay.Token == "" {
			return errors.New("this controller does not have a relay URL")
		}
		return writeFile(*out, []byte(config.Relay.Token+"\n"), false)
	case "relay":
		listen := flags.String("listen", "127.0.0.1:7444", "listen address (public listeners require TLS)")
		keyPath := flags.String("token-file", "relay.key", "private token from relay-key")
		cert := flags.String("cert", "", "public TLS certificate PEM")
		key := flags.String("key", "", "public TLS private key PEM")
		logPath := flags.String("log-file", "", "optional relay diagnostic log file")
		if err := parse(flags, args); err != nil {
			return err
		}
		token, err := os.ReadFile(*keyPath)
		if err != nil {
			return err
		}
		if *logPath != "" {
			file, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				return err
			}
			defer file.Close()
			previous := log.Writer()
			log.SetOutput(file)
			defer log.SetOutput(previous)
		}
		return link.ServeRelay(ctx, *listen, strings.TrimSpace(string(token)), *cert, *key)
	default:
		return fmt.Errorf("unknown command %q; run aicluster help", command)
	}
}

func parse(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return nil
}

func leadingArguments(args []string, max int) ([]string, []string) {
	n := 0
	for n < len(args) && n < max && !strings.HasPrefix(args[n], "-") {
		n++
	}
	return args[:n], args[n:]
}

func pin(path string, words []string, on, workers string) error {
	if len(words) != 2 || !namePattern.MatchString(words[0]) || (on == "") == (workers == "") {
		return errors.New("pin requires NAME MODEL.gguf and one of --on or --workers")
	}
	if _, err := inspectModel(words[1]); err != nil {
		return err
	}
	m, err := filepath.Abs(words[1])
	if err != nil {
		return err
	}
	var config controllerConfig
	if err := loadConfig(path, &config); err != nil {
		return err
	}
	names, err := workerNames(workers)
	if err != nil {
		return err
	}
	if on != "" {
		names = append(names, on)
	}
	for _, name := range names {
		exists := false
		for _, peer := range config.Workers {
			exists = exists || peer.ID == name
		}
		if !exists {
			return fmt.Errorf("worker %q is not paired", name)
		}
	}
	if config.Models == nil {
		config.Models = make(map[string]assignment)
	}
	config.Models[words[0]] = assignment{Path: m, Worker: on, Workers: workers}
	return saveConfig(path, config, true)
}

func defaultRuntime() string {
	if override := os.Getenv("AICLUSTER_RUNTIME"); override != "" {
		return override
	}
	binary, err := os.Executable()
	if err != nil {
		return "runtime"
	}
	return filepath.Join(filepath.Dir(binary), "runtime")
}

func runCommand(ctx context.Context, configPath string, flags *flag.FlagSet, args []string) error {
	var options runOptions
	flags.StringVar(&options.Mode, "mode", "auto", "auto, local or split")
	flags.StringVar(&options.Worker, "on", "", "run the whole model on this worker")
	flags.StringVar(&options.Workers, "workers", "", "comma-separated workers to use for model splitting")
	flags.StringVar(&options.Runtime, "runtime", defaultRuntime(), "directory containing the local inference engine")
	flags.StringVar(&options.Prompt, "prompt", "", "generate one answer and exit")
	flags.IntVar(&options.Context, "context", 4096, "model context in tokens")
	flags.IntVar(&options.MaxTokens, "max-tokens", 256, "maximum tokens in a CLI answer")
	flags.IntVar(&options.GPULayers, "gpu-layers", -1, "GPU layers for a whole model: -1 auto, -2 all, 0 CPU")
	flags.IntVar(&options.Serve, "serve", 0, "expose a localhost OpenAI API on this port")
	flags.BoolVar(&options.IncludeLocal, "include-local", false, "include this PC's GPUs in a forced split")
	flags.BoolVar(&options.AllowCPU, "allow-cpu-shards", false, "allow paired CPU-only workers in a split")
	first, remaining := leadingArguments(args, 1)
	if err := flags.Parse(remaining); err != nil {
		return err
	}
	words := append(first, flags.Args()...)
	if len(words) != 1 {
		return errors.New("run needs one GGUF model path or a saved assignment")
	}
	options.Path = words[0]
	var config controllerConfig
	if err := loadConfig(configPath, &config); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if saved, ok := config.Models[options.Path]; ok {
		options.Path = saved.Path
		if options.Worker == "" && options.Workers == "" && options.Mode == "auto" {
			options.Worker, options.Workers = saved.Worker, saved.Workers
		}
	}
	return runModel(ctx, config, options)
}
