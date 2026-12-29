package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	harness "github.com/opencost/opencost-plugins/pkg/test/pkg/harness"
	"github.com/opencost/opencost/core/pkg/model/pb"
	zlog "github.com/rs/zerolog/log"
)

// configValue must never be printed. It needs no escaping, so a JSON log line shows it as is.
const (
	configValue = "do-not-print-this"
	fakeConfig  = `{"fake":"` + configValue + `"}`
)

// fakePlugins stands in for the env, the plugin processes and the validators.
type fakePlugins struct {
	t           *testing.T
	tmpDir      string
	pluginsDir  string
	env         map[string]string
	invokeErr   map[string]error        // by plugin, fails the daily request
	hourlyErr   map[string]error        // by plugin, fails the hourly request
	validateErr map[string]error        // by plugin
	respErrors  map[string]string       // by plugin, returned inside the response
	invoked     []string                // one entry per request
	validated   []string                // one entry per validator call
	requests    []*pb.CustomCostRequest // in call order
	now         time.Time
}

// newFakePlugins points TMPDIR at an empty directory so leftover temp files are visible,
// and gives each name in withValidator a validator file.
func newFakePlugins(t *testing.T, withValidator ...string) *fakePlugins {
	t.Helper()
	f := &fakePlugins{
		t:          t,
		tmpDir:     t.TempDir(),
		pluginsDir: t.TempDir(),
		env:        map[string]string{},
	}
	t.Setenv("TMPDIR", f.tmpDir)

	for _, plugin := range withValidator {
		dir := filepath.Join(f.pluginsDir, plugin, "cmd", "validator", "main")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("creating validator dir: %s", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0o600); err != nil {
			t.Fatalf("writing validator: %s", err)
		}
	}
	return f
}

func (f *fakePlugins) deps() deps {
	return deps{
		pluginsDir: f.pluginsDir,
		getenv:     func(key string) string { return f.env[key] },
		invoke:     f.invoke,
		validate:   f.validate,
		now:        func() time.Time { return f.now },
	}
}

func (f *fakePlugins) invoke(pathToConfig, pathToPluginSrc string, req *pb.CustomCostRequest) ([]*pb.CustomCostResponse, error) {
	f.t.Helper()
	// the real harness takes the handshake cookie from the file name
	plugin, _, _ := strings.Cut(filepath.Base(pathToConfig), "_")
	f.invoked = append(f.invoked, plugin)
	f.requests = append(f.requests, req)

	if want := f.pluginsDir + "/" + plugin + "/cmd/main/main.go"; pathToPluginSrc != want {
		f.t.Errorf("plugin source = %q, want %q", pathToPluginSrc, want)
	}
	config, err := os.ReadFile(pathToConfig)
	if err != nil || string(config) != fakeConfig {
		f.t.Errorf("config file holds %q (err %v), want %q", config, err, fakeConfig)
	}
	// earlier plugins must have cleaned up already
	f.assertTempFiles(plugin + "_config.json")

	hourly := req.Resolution.AsDuration() == time.Hour
	if !hourly && f.invokeErr[plugin] != nil {
		return nil, f.invokeErr[plugin]
	}
	if hourly && f.hourlyErr[plugin] != nil {
		return nil, f.hourlyErr[plugin]
	}

	resp := &pb.CustomCostResponse{Domain: plugin + "-daily"}
	if hourly {
		resp.Domain = plugin + "-hourly"
	}
	if msg := f.respErrors[plugin]; msg != "" {
		resp.Errors = []string{msg}
	}
	return []*pb.CustomCostResponse{resp}, nil
}

func (f *fakePlugins) validate(validator, hourlyPath, dailyPath string) error {
	f.t.Helper()
	plugin, _, _ := strings.Cut(filepath.Base(dailyPath), "_")
	f.validated = append(f.validated, plugin)

	if want := f.pluginsDir + "/" + plugin + "/cmd/validator/main/main.go"; validator != want {
		f.t.Errorf("validator = %q, want %q", validator, want)
	}
	for path, want := range map[string]string{hourlyPath: plugin + "-hourly", dailyPath: plugin + "-daily"} {
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), want) {
			f.t.Errorf("response file %s holds %q (err %v), want it to mention %q", path, data, err, want)
		}
	}
	return f.validateErr[plugin]
}

// assertTempFiles fails unless every file in TMPDIR starts with the given prefix.
// An empty prefix means there must be no files at all.
func (f *fakePlugins) assertTempFiles(prefix string) {
	f.t.Helper()
	entries, err := os.ReadDir(f.tmpDir)
	if err != nil {
		f.t.Fatalf("reading temp dir: %s", err)
	}
	for _, entry := range entries {
		if prefix == "" || !strings.HasPrefix(entry.Name(), prefix) {
			f.t.Errorf("leftover temp file %s", entry.Name())
		}
	}
}

// captureOutput runs fn and returns what it wrote to stdout, and to stderr or the logger.
func captureOutput(t *testing.T, fn func()) (stdout, logs string) {
	t.Helper()
	dir := t.TempDir()
	outFile, outErr := os.Create(filepath.Join(dir, "stdout"))
	logFile, logErr := os.Create(filepath.Join(dir, "logs"))
	if err := errors.Join(outErr, logErr); err != nil {
		t.Fatalf("creating capture files: %s", err)
	}

	func() {
		prevOut, prevErr, prevLogger := os.Stdout, os.Stderr, zlog.Logger
		defer func() { os.Stdout, os.Stderr, zlog.Logger = prevOut, prevErr, prevLogger }()
		os.Stdout, os.Stderr, zlog.Logger = outFile, logFile, zlog.Output(logFile)
		fn()
	}()

	out, outErr := os.ReadFile(outFile.Name())
	logged, logErr := os.ReadFile(logFile.Name())
	if err := errors.Join(outErr, logErr, outFile.Close(), logFile.Close()); err != nil {
		t.Fatalf("reading captured output: %s", err)
	}
	return string(out), string(logged)
}

func assertNames(t *testing.T, what string, got []string, want string) {
	t.Helper()
	if joined := strings.Join(got, ","); joined != want {
		t.Errorf("%s = %q, want %q", what, joined, want)
	}
}

func TestRunPlugins(t *testing.T) {
	boom := errors.New("boom")
	configured := func(plugins ...string) map[string]string {
		env := map[string]string{}
		for _, plugin := range plugins {
			env[envVarName(plugin)] = fakeConfig
		}
		return env
	}

	tests := []struct {
		name        string
		plugins     []string
		env         map[string]string
		validators  []string
		invokeErr   map[string]error
		hourlyErr   map[string]error
		validateErr map[string]error
		respErrors  map[string]string

		wantPassed    string
		wantSkipped   string
		wantFailed    string
		wantInvoked   string
		wantValidated string
		wantErr       []string // substrings of the error, none means success
	}{
		{
			name:          "config present passes",
			plugins:       []string{"openai"},
			env:           configured("openai"),
			validators:    []string{"openai"},
			wantPassed:    "openai",
			wantInvoked:   "openai,openai",
			wantValidated: "openai",
		},
		{
			name:        "no validator still passes",
			plugins:     []string{"openai"},
			env:         configured("openai"),
			wantPassed:  "openai",
			wantInvoked: "openai,openai",
		},
		{
			name:        "missing config is skipped and the next plugin runs",
			plugins:     []string{"datadog", "openai"},
			env:         configured("openai"),
			wantPassed:  "openai",
			wantSkipped: "datadog",
			wantInvoked: "openai,openai",
		},
		{
			name:        "every config missing is an error",
			plugins:     []string{"datadog", "openai"},
			wantSkipped: "datadog,openai",
			wantErr:     []string{"nothing tested", "datadog", "openai"},
		},
		{
			name:        "failed daily request does not stop later plugins",
			plugins:     []string{"datadog", "openai"},
			env:         configured("datadog", "openai"),
			invokeErr:   map[string]error{"datadog": boom},
			wantPassed:  "openai",
			wantFailed:  "datadog",
			wantInvoked: "datadog,openai,openai",
			wantErr:     []string{"plugin datadog", "daily costs", "boom"},
		},
		{
			name:        "failed hourly request does not stop later plugins",
			plugins:     []string{"datadog", "openai"},
			env:         configured("datadog", "openai"),
			validators:  []string{"datadog"},
			hourlyErr:   map[string]error{"datadog": boom},
			wantPassed:  "openai",
			wantFailed:  "datadog",
			wantInvoked: "datadog,datadog,openai,openai",
			wantErr:     []string{"plugin datadog", "hourly costs", "boom"},
		},
		{
			name:          "validator failure does not stop later plugins",
			plugins:       []string{"datadog", "openai"},
			env:           configured("datadog", "openai"),
			validators:    []string{"datadog", "openai"},
			validateErr:   map[string]error{"datadog": boom},
			wantPassed:    "openai",
			wantFailed:    "datadog",
			wantInvoked:   "datadog,datadog,openai,openai",
			wantValidated: "datadog,openai",
			wantErr:       []string{"plugin datadog", "boom"},
		},
		{
			name:        "unmarshallable response fails the plugin",
			plugins:     []string{"datadog"},
			env:         configured("datadog"),
			validators:  []string{"datadog"},
			respErrors:  map[string]string{"datadog": "\xff"},
			wantFailed:  "datadog",
			wantInvoked: "datadog,datadog",
			wantErr:     []string{"plugin datadog", "marshalling"},
		},
		{
			name:        "unusable plugin name fails without stopping later plugins",
			plugins:     []string{"a/b", "openai"},
			env:         configured("a/b", "openai"),
			wantPassed:  "openai",
			wantFailed:  "a/b",
			wantInvoked: "openai,openai",
			wantErr:     []string{"plugin a/b", "config file"},
		},
		{
			name:        "failures are reported alongside skips",
			plugins:     []string{"datadog", "openai"},
			env:         configured("openai"),
			invokeErr:   map[string]error{"openai": boom},
			wantSkipped: "datadog",
			wantFailed:  "openai",
			wantInvoked: "openai",
			wantErr:     []string{"plugin openai", "boom"},
		},
		{
			name:        "blank names are ignored and names are trimmed",
			plugins:     []string{"", " openai ", "  "},
			env:         configured("openai"),
			wantPassed:  "openai",
			wantInvoked: "openai,openai",
		},
		{
			name:    "only blank names requests nothing",
			plugins: []string{"", " "},
		},
		{
			name:        "hyphenated plugin reads an underscored env var",
			plugins:     []string{"mongodb-atlas"},
			env:         map[string]string{"MONGODB_ATLAS_CONFIG": fakeConfig},
			wantPassed:  "mongodb-atlas",
			wantInvoked: "mongodb-atlas,mongodb-atlas",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakePlugins(t, tt.validators...)
			if tt.env != nil {
				f.env = tt.env
			}
			f.invokeErr, f.hourlyErr = tt.invokeErr, tt.hourlyErr
			f.validateErr, f.respErrors = tt.validateErr, tt.respErrors

			var r results
			stdout, logs := captureOutput(t, func() { r = runPlugins(tt.plugins, f.deps()) })
			err := r.err()
			if strings.Contains(stdout+logs, configValue) {
				t.Errorf("output leaks the config: stdout %q, logs %q", stdout, logs)
			}

			assertNames(t, "passed", r.passed, tt.wantPassed)
			assertNames(t, "skipped", r.skipped, tt.wantSkipped)
			assertNames(t, "failed", r.failed, tt.wantFailed)
			assertNames(t, "invoked", f.invoked, tt.wantInvoked)
			assertNames(t, "validated", f.validated, tt.wantValidated)
			f.assertTempFiles("")

			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %s", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			if strings.Contains(err.Error(), configValue) {
				t.Errorf("error %q leaks the config", err)
			}
		})
	}
}

func TestRunOutput(t *testing.T) {
	f := newFakePlugins(t)
	f.env = map[string]string{"OPENAI_CONFIG": fakeConfig, "MONGODB_ATLAS_CONFIG": fakeConfig}
	f.invokeErr = map[string]error{"mongodb-atlas": errors.New("boom")}

	stdout, logs := captureOutput(t, func() {
		if err := run([]string{"datadog", "openai", "mongodb-atlas"}, f.deps()); err == nil {
			t.Error("expected an error, got nil")
		}
	})

	if want := "::warning::plugin datadog was skipped: DATADOG_CONFIG is not set\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	if want := "summary: passed=[openai] skipped=[datadog] failed=[mongodb-atlas]"; strings.Count(logs, want) != 1 {
		t.Errorf("logs %q do not contain %q once", logs, want)
	}
}

// The clock is in a zone with DST, half an hour before UTC midnight and just after
// the change, so arithmetic on the local calendar would pick different days.
func TestRunPluginsRequestWindows(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("loading location: %s", err)
	}
	day := func(d int) time.Time { return time.Date(2026, time.March, d, 0, 0, 0, 0, time.UTC) }

	f := newFakePlugins(t)
	f.env[envVarName("openai")] = fakeConfig
	f.now = time.Date(2026, time.March, 10, 23, 30, 0, 0, time.UTC).In(newYork)

	if err := run([]string{"openai"}, f.deps()); err != nil {
		t.Fatalf("unexpected error: %s", err)
	}
	if len(f.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(f.requests))
	}

	for i, want := range []struct {
		start, end time.Time
		step       time.Duration
	}{
		{start: day(3), end: day(11), step: 24 * time.Hour},
		{start: day(6), end: day(7), step: time.Hour},
	} {
		req := f.requests[i]
		if got := req.Start.AsTime(); !got.Equal(want.start) {
			t.Errorf("request %d start = %s, want %s", i, got, want.start)
		}
		if got := req.End.AsTime(); !got.Equal(want.end) {
			t.Errorf("request %d end = %s, want %s", i, got, want.end)
		}
		if got := req.Resolution.AsDuration(); got != want.step {
			t.Errorf("request %d resolution = %s, want %s", i, got, want.step)
		}
	}
}

func TestExecute(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		env       map[string]string
		invokeErr map[string]error
		want      int
		wantUsage bool // usage text belongs to flag errors only
	}{
		{name: "passing plugin", args: []string{"--plugins=openai"}, env: map[string]string{"OPENAI_CONFIG": fakeConfig}, want: 0},
		{name: "no plugins requested", args: []string{}, want: 0},
		{name: "failing plugin", args: []string{"-p", "openai"}, env: map[string]string{"OPENAI_CONFIG": fakeConfig}, invokeErr: map[string]error{"openai": errors.New("boom")}, want: 1},
		{name: "no config at all", args: []string{"--plugins=openai"}, want: 1},
		{name: "unknown flag", args: []string{"--nope"}, want: 1, wantUsage: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakePlugins(t)
			// execute derives the plugins dir from the working directory
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatalf("getting working directory: %s", err)
			}
			f.pluginsDir = cwd + "/pkg/plugins"
			if tt.env != nil {
				f.env = tt.env
			}
			f.invokeErr = tt.invokeErr

			var got int
			stdout, logs := captureOutput(t, func() { got = execute(tt.args, f.deps()) })
			if got != tt.want {
				t.Errorf("exit code = %d, want %d", got, tt.want)
			}
			if output := stdout + logs; strings.Contains(output, "Usage:") != tt.wantUsage {
				t.Errorf("output %q, want usage text %t", output, tt.wantUsage)
			}
			f.assertTempFiles("")
		})
	}
}

// No plugin starts here: the build fails because the source file does not exist.
// The harness used to exit the whole process for a plugin that did not start.
func TestInvokePluginReturnsError(t *testing.T) {
	dir := t.TempDir()

	resp, err := harness.InvokePlugin(filepath.Join(dir, "openai_config.json"), filepath.Join(dir, "missing.go"), &pb.CustomCostRequest{})
	if err == nil || !strings.Contains(err.Error(), "error building plugin openai") {
		t.Errorf("error = %v, want a build error naming the plugin", err)
	}
	if resp != nil {
		t.Errorf("response = %v, want nil", resp)
	}
}

func TestInvokeValidator(t *testing.T) {
	// exits non-zero unless it gets the daily path first, then the hourly path
	const validator = `package main

import "os"

func main() {
	println("validator-says")
	if len(os.Args) != 3 || os.Args[1] != "daily" || os.Args[2] != "hourly" {
		os.Exit(1)
	}
}
`
	path := filepath.Join(t.TempDir(), "main.go")
	if err := os.WriteFile(path, []byte(validator), 0o600); err != nil {
		t.Fatalf("writing validator: %s", err)
	}

	tests := []struct {
		name          string
		hourly, daily string
		wantErr       bool
	}{
		{name: "passing validator", hourly: "hourly", daily: "daily"},
		{name: "failing validator", hourly: "daily", daily: "hourly", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			stdout, logs := captureOutput(t, func() { err = invokeValidator(path, tt.hourly, tt.daily) })
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error %t", err, tt.wantErr)
			}
			// shown once: printed when it passes, carried by the error when it fails
			all := stdout + logs
			if err != nil {
				all += err.Error()
				if !strings.Contains(err.Error(), "validator-says") {
					t.Errorf("error %q lacks the validator output", err)
				}
			}
			if strings.Count(all, "validator-says") != 1 {
				t.Errorf("validator output not shown exactly once: %q", all)
			}
		})
	}
}
