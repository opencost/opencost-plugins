package harness

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/opencost/opencost/core/pkg/model/pb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	fakePlugin   = "testdata/fake/main.go"
	brokenPlugin = "testdata/broken/main.go"

	// testLimit fails a test whose invocation never returns. It leaves room for a
	// first build of the fake plugin on a busy machine.
	testLimit = 2 * time.Minute
)

type invocation struct {
	resp []*pb.CustomCostResponse
	err  error
}

// shortTempDir points TMPDIR at an empty folder, so leftovers are visible. Call it
// after anything else that creates temp folders. The path is short because plugins
// create unix sockets in it, and those have a length limit.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "h")
	if err != nil {
		t.Fatalf("creating temp dir: %s", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("TMPDIR", dir)
	return dir
}

// writeConfig returns a config for the fake plugin, and the file it writes its PID to.
func writeConfig(t *testing.T, mode string) (configFile, pidFile string) {
	t.Helper()
	dir := t.TempDir()
	configFile = filepath.Join(dir, "fake_config.json")
	pidFile = filepath.Join(dir, "pid")
	data, err := json.Marshal(map[string]string{"mode": mode, "pidFile": pidFile})
	if err != nil {
		t.Fatalf("marshalling config: %s", err)
	}
	if err := os.WriteFile(configFile, data, 0o600); err != nil {
		t.Fatalf("writing config: %s", err)
	}
	// only a failing test leaves a plugin behind
	t.Cleanup(func() {
		if pid, err := readPID(pidFile); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return configFile, pidFile
}

func readPID(pidFile string) (int, error) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(data))
}

// invokeWithin fails the test if the invocation does not return within testLimit.
func invokeWithin(t *testing.T, invoke func() ([]*pb.CustomCostResponse, error)) invocation {
	t.Helper()
	done := make(chan invocation, 1)
	go func() {
		resp, err := invoke()
		done <- invocation{resp: resp, err: err}
	}()
	select {
	case got := <-done:
		return got
	case <-time.After(testLimit):
		t.Fatalf("the harness did not return within %s", testLimit)
		return invocation{}
	}
}

func assertProcessGone(t *testing.T, pidFile string) {
	t.Helper()
	pid, err := readPID(pidFile)
	if err != nil {
		t.Fatalf("the plugin did not record its PID: %s", err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("plugin process %d is still there (signal 0: %v)", pid, err)
	}
}

func assertNoFolders(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading temp dir: %s", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			t.Errorf("leftover temp folder %s", entry.Name())
		}
	}
}

func TestInvokePlugin(t *testing.T) {
	absolute, err := filepath.Abs(fakePlugin)
	if err != nil {
		t.Fatalf("resolving fake plugin: %s", err)
	}

	for name, src := range map[string]string{"relative source path": fakePlugin, "absolute source path": absolute} {
		t.Run(name, func(t *testing.T) {
			config, pidFile := writeConfig(t, "ok")
			tmp := shortTempDir(t)
			start := timestamppb.New(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))

			got := invokeWithin(t, func() ([]*pb.CustomCostResponse, error) {
				return InvokePlugin(config, src, &pb.CustomCostRequest{Start: start})
			})

			if got.err != nil {
				t.Fatalf("unexpected error: %s", got.err)
			}
			if len(got.resp) != 1 || got.resp[0].Domain != "fake" || !got.resp[0].Start.AsTime().Equal(start.AsTime()) {
				t.Errorf("response = %v, want one from the fake plugin with the requested start", got.resp)
			}
			assertProcessGone(t, pidFile)
			assertNoFolders(t, tmp)
		})
	}
}

func TestInvokePluginFailures(t *testing.T) {
	const short = 2 * time.Second

	tests := []struct {
		name           string
		mode           string
		startTimeout   time.Duration
		requestTimeout time.Duration
		within         time.Duration // 0 leaves the duration unchecked
		wantErr        []string
	}{
		{
			name: "hangs before serving",
			mode: "hang-start",
			// long enough for the plugin to start and record its PID on a busy machine
			startTimeout:   15 * time.Second,
			requestTimeout: pluginRequestTimeout,
			// go-plugin's own start limit is 1 minute, with the same error, so only
			// the time taken shows that ours was used
			within:  45 * time.Second,
			wantErr: []string{"error connecting to plugin fake", "timeout"},
		},
		{
			name:           "hangs while answering",
			mode:           "hang-request",
			startTimeout:   pluginStartTimeout,
			requestTimeout: short,
			wantErr:        []string{"error requesting costs from plugin fake", "limit 2s", "DeadlineExceeded"},
		},
		{
			name:           "stops responding altogether",
			mode:           "freeze-request",
			startTimeout:   pluginStartTimeout,
			requestTimeout: short,
			wantErr:        []string{"error requesting costs from plugin fake", "limit 2s", "DeadlineExceeded"},
		},
		{
			name:           "crashes while answering",
			mode:           "crash-request",
			startTimeout:   pluginStartTimeout,
			requestTimeout: pluginRequestTimeout,
			wantErr:        []string{"error requesting costs from plugin fake", "Unavailable"},
		},
		{
			name:           "exits at once",
			mode:           "exit",
			startTimeout:   pluginStartTimeout,
			requestTimeout: pluginRequestTimeout,
			wantErr:        []string{"error connecting to plugin fake"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.within > 0 {
				// keeps a first build out of the measured time
				if output, err := exec.Command("go", "build", "-o", os.DevNull, fakePlugin).CombinedOutput(); err != nil {
					t.Fatalf("building fake plugin: %s, output: %s", err, output)
				}
			}
			config, pidFile := writeConfig(t, tt.mode)
			tmp := shortTempDir(t)

			began := time.Now()
			got := invokeWithin(t, func() ([]*pb.CustomCostResponse, error) {
				return invokePlugin(config, fakePlugin, &pb.CustomCostRequest{},
					limits{build: pluginBuildTimeout, start: tt.startTimeout, request: tt.requestTimeout})
			})
			if took := time.Since(began); tt.within > 0 && took > tt.within {
				t.Errorf("took %s, want at most %s", took, tt.within)
			}

			if got.err == nil {
				t.Fatalf("expected an error, got response %v", got.resp)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(got.err.Error(), want) {
					t.Errorf("error %q does not contain %q", got.err, want)
				}
			}
			if got.resp != nil {
				t.Errorf("response = %v, want nil", got.resp)
			}
			assertProcessGone(t, pidFile)
			assertNoFolders(t, tmp)
		})
	}
}

// The answer is already in when this plugin freezes, so only its shutdown is affected.
func TestInvokePluginFreezesAfterAnswering(t *testing.T) {
	config, pidFile := writeConfig(t, "freeze-shutdown")
	tmp := shortTempDir(t)

	got := invokeWithin(t, func() ([]*pb.CustomCostResponse, error) {
		return InvokePlugin(config, fakePlugin, &pb.CustomCostRequest{})
	})

	if got.err != nil {
		t.Fatalf("unexpected error: %s", got.err)
	}
	if len(got.resp) != 1 || got.resp[0].Domain != "fake" {
		t.Errorf("response = %v, want one from the fake plugin", got.resp)
	}
	if _, err := os.Stat(pidFile + ".frozen"); err != nil {
		t.Errorf("the plugin did not freeze on shutdown: %s", err)
	}
	assertProcessGone(t, pidFile)
	assertNoFolders(t, tmp)
}

// A plugin that fails to start at all has no process to stop.
func TestStopPluginNeverStarted(t *testing.T) {
	cmd := exec.Command("never-started")

	stopPlugin(plugin.NewClient(&plugin.ClientConfig{Cmd: cmd}), cmd)

	if cmd.Process != nil {
		t.Errorf("process = %v, want none", cmd.Process)
	}
}

func TestInvokePluginBuildLimit(t *testing.T) {
	config, _ := writeConfig(t, "ok")
	tmp := shortTempDir(t)

	got := invokeWithin(t, func() ([]*pb.CustomCostResponse, error) {
		// over before any build can finish
		return invokePlugin(config, fakePlugin, &pb.CustomCostRequest{},
			limits{build: time.Nanosecond, start: pluginStartTimeout, request: pluginRequestTimeout})
	})

	if got.err == nil {
		t.Fatalf("expected an error, got response %v", got.resp)
	}
	for _, want := range []string{"error building plugin fake", "limit of 1ns"} {
		if !strings.Contains(got.err.Error(), want) {
			t.Errorf("error %q does not contain %q", got.err, want)
		}
	}
	if got.resp != nil {
		t.Errorf("response = %v, want nil", got.resp)
	}
	assertNoFolders(t, tmp)
}

func TestInvokePluginBuildFailure(t *testing.T) {
	config, _ := writeConfig(t, "ok")
	tmp := shortTempDir(t)

	resp, err := InvokePlugin(config, brokenPlugin, &pb.CustomCostRequest{})

	if err == nil {
		t.Fatalf("expected an error, got response %v", resp)
	}
	for _, want := range []string{"error building plugin fake", "undefined: undefinedInBrokenPlugin"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if resp != nil {
		t.Errorf("response = %v, want nil", resp)
	}
	assertNoFolders(t, tmp)
}
