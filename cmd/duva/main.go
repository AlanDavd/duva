// Command duva runs API contract tests against HTTP and gRPC services.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/AlanDavd/duva/internal/config"
	"github.com/AlanDavd/duva/internal/contract"
	"github.com/AlanDavd/duva/internal/report"
	"github.com/AlanDavd/duva/internal/runner"
	"github.com/AlanDavd/duva/internal/transport"
)

const (
	exitPass   = 0
	exitFail   = 1
	exitConfig = 2
)

const usage = `duva: contract tests for HTTP and gRPC services

Usage:
  duva init                      scaffold duva.yaml and contracts/example.yaml
  duva run [flags] [paths...]    run contracts (default: ./contracts)
  duva version                   print the version

Run flags:
  --config path        config file (default duva.yaml)
  --env name           apply environments.<name> from the config (default $DUVA_ENV)
  --tags a,b           only tests tagged with any of these
  --concurrency N      files run in parallel (default NumCPU)
  --report json:PATH   also write a JSON report (PATH "-" = stdout; terminal output moves to stderr)

Exit codes: 0 pass, 1 test failures, 2 config/contract error`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(exitConfig)
	}
	var err error
	code := exitPass
	switch os.Args[1] {
	case "init":
		err = initProject()
	case "run":
		code, err = run(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("duva", buildVersion())
		return
	case "-h", "--help", "help":
		fmt.Println(usage)
		return
	default:
		err = fmt.Errorf("unknown command %q\n\n%s", os.Args[1], usage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "duva:", err)
		if code == exitPass {
			code = exitConfig
		}
	}
	os.Exit(code)
}

// version is set by release builds: -ldflags "-X main.version=v1.2.3".
var version = ""

// buildVersion falls back to the module version, which `go install ...@v1.2.3` records.
func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "dev"
}

func run(args []string) (int, error) {
	fl := flag.NewFlagSet("run", flag.ContinueOnError)
	cfgPath := fl.String("config", "duva.yaml", "config file")
	env := fl.String("env", os.Getenv("DUVA_ENV"), "environment name")
	tags := fl.String("tags", "", "comma-separated tags")
	concurrency := fl.Int("concurrency", runtime.NumCPU(), "files run in parallel")
	reportFlag := fl.String("report", "", "json:PATH")
	if err := fl.Parse(args); err != nil {
		return exitConfig, err
	}
	var jsonPath string
	if *reportFlag != "" {
		format, path, _ := strings.Cut(*reportFlag, ":")
		if format != "json" || path == "" {
			return exitConfig, fmt.Errorf("--report %q: expected json:PATH", *reportFlag)
		}
		jsonPath = path
	}

	cfg, err := config.Load(*cfgPath, *env)
	if errors.Is(err, fs.ErrNotExist) {
		return exitConfig, fmt.Errorf("%s not found (run `duva init` or pass --config)", *cfgPath)
	}
	if err != nil {
		return exitConfig, err
	}

	paths, err := findContracts(fl.Args())
	if err != nil {
		return exitConfig, err
	}
	files, err := contract.LoadAll(paths, contract.Defaults{Strict: cfg.Defaults.Strict, Retries: cfg.Defaults.Retries})
	if err != nil {
		return exitConfig, err
	}
	var tagList []string
	if *tags != "" {
		tagList = strings.Split(*tags, ",")
	}
	files = contract.Select(files, tagList)
	if len(files) == 0 {
		return exitConfig, fmt.Errorf("no tests match tags %q", *tags)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	client := transport.NewClient(cfg)
	defer client.Close()

	termOut := os.Stdout
	if jsonPath == "-" {
		termOut = os.Stderr // keep stdout clean for the JSON document
	}
	out := report.New(report.Options{Secrets: cfg.Secrets, Terminal: termOut, Color: useColor(termOut), JSONPath: jsonPath})
	start := time.Now()
	if err := runner.New(client, *concurrency).Run(ctx, files, out.File); err != nil {
		return exitConfig, err
	}
	summary, err := out.Finish(time.Since(start))
	if err != nil {
		return exitConfig, fmt.Errorf("writing report: %w", err)
	}
	if summary.Failed > 0 {
		return exitFail, nil
	}
	return exitPass, nil
}

// findContracts expands args (files, directories, or single-level globs; let
// the shell handle **) into .yaml/.yml files. Default: ./contracts.
func findContracts(args []string) ([]string, error) {
	if len(args) == 0 {
		args = []string{"contracts"}
	}
	var out []string
	for _, a := range args {
		matches, err := filepath.Glob(a)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("%s: no such file or directory", a)
		}
		for _, m := range matches {
			err := filepath.WalkDir(m, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				ext := filepath.Ext(p)
				if !d.IsDir() && (ext == ".yaml" || ext == ".yml" || p == m) {
					out = append(out, p)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil, fmt.Errorf("no contract files found in %v", args)
	}
	return out, nil
}

func useColor(f *os.File) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

const exampleConfig = `http:
  base_url: ${API_URL}
  timeout: 10s
  # headers: {X-Client: duva}        # sent on every request

# environments:                      # duva run --env staging
#   staging:
#     http: {base_url: https://staging.example.com}

# grpc:
#   address: ${GRPC_ADDR}
#   tls: false
#   proto_paths: [./proto]
#   proto_files: [example/v1/example.proto]

defaults:
  strict: false
`

const exampleContract = `tags: [example]

tests:
  - name: health check
    http:
      method: GET
      path: /health
    expect:
      status: 200
`

func initProject() error {
	if err := os.MkdirAll("contracts", 0o755); err != nil {
		return err
	}
	for path, content := range map[string]string{
		"duva.yaml":              exampleConfig,
		"contracts/example.yaml": exampleContract,
	} {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			fmt.Println("exists, skipped:", path)
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.WriteString(content)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		fmt.Println("created:", path)
	}
	return nil
}
