package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/opencost/opencost/core/pkg/model/pb"
	ocplugin "github.com/opencost/opencost/core/pkg/plugin"
)

const (
	// generous, because a first build downloads modules
	pluginBuildTimeout = 10 * time.Minute
	// processes started by "go build" can hold its output open after it is killed
	pluginBuildWaitDelay = 5 * time.Second
	pluginStartTimeout   = time.Minute
	// generous, because real plugins wait out rate limits
	pluginRequestTimeout = 10 * time.Minute
	// how long a plugin gets to shut down before its process is killed
	pluginStopGracePeriod = 5 * time.Second
)

// limits is how long each step of an invocation may take.
type limits struct {
	build, start, request time.Duration
}

// the test harness is designed to run plugins locally, and return the results
// the harness expects to be given a path to a valid config, and a path to a plugin implementation
// it does not take binaries, it builds the plugin from source
func InvokePlugin(pathToConfig, pathToPluginSrc string, req *pb.CustomCostRequest) ([]*pb.CustomCostResponse, error) {
	return invokePlugin(pathToConfig, pathToPluginSrc, req, limits{
		build:   pluginBuildTimeout,
		start:   pluginStartTimeout,
		request: pluginRequestTimeout,
	})
}

func invokePlugin(pathToConfig, pathToPluginSrc string, req *pb.CustomCostRequest, limit limits) ([]*pb.CustomCostResponse, error) {
	filename := path.Base(pathToConfig)
	pluginName := strings.Split(filename, "_")[0]

	// run a built binary rather than "go run": killing "go run" leaves the plugin
	// running and holding the output pipes open, so client.Kill never returns
	buildDir, err := os.MkdirTemp("", "plugin-build-*")
	if err != nil {
		return nil, fmt.Errorf("error creating build folder for plugin %s: %w", pluginName, err)
	}
	defer func() { _ = os.RemoveAll(buildDir) }()

	binary := filepath.Join(buildDir, pluginName)
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), limit.build)
	defer cancelBuild()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", binary, pathToPluginSrc)
	build.WaitDelay = pluginBuildWaitDelay
	output, err := build.CombinedOutput()
	if err != nil {
		if errors.Is(buildCtx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("not finished within the limit of %s: %w", limit.build, err)
		}
		return nil, fmt.Errorf("error building plugin %s: %w, output: %s", pluginName, err, output)
	}

	// Create an hclog.Logger
	logger := hclog.New(&hclog.LoggerOptions{
		Name:   "plugin",
		Output: os.Stdout,
		Level:  hclog.Debug,
	})
	var handshakeConfig = plugin.HandshakeConfig{
		ProtocolVersion:  1,
		MagicCookieKey:   "PLUGIN_NAME",
		MagicCookieValue: pluginName,
	}
	// pluginMap is the map of plugins we can dispense.
	var pluginMap = map[string]plugin.Plugin{
		"CustomCostSource": &ocplugin.CustomCostPlugin{},
	}
	// We're a host! Start by launching the plugin process.
	cmd := exec.Command(binary, pathToConfig)
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  handshakeConfig,
		Plugins:          pluginMap,
		Cmd:              cmd,
		Logger:           logger,
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		StartTimeout:     limit.start,
	})

	defer stopPlugin(client, cmd)
	//log.Infof("got protocol: %s", client.Protocol())
	// Connect via RPC
	rpcClient, err := client.Client()
	if err != nil {
		return nil, fmt.Errorf("error connecting to plugin %s: %w", pluginName, err)
	}

	// Request the plugin. This uses the gRPC client directly because
	// CustomCostSource.GetCustomCosts takes no deadline, and returns a broken
	// connection as an ordinary response.
	ctx, cancel := context.WithTimeout(context.Background(), limit.request)
	defer cancel()
	conn := rpcClient.(*plugin.GRPCClient).Conn
	resp, err := pb.NewCustomCostsSourceClient(conn).GetCustomCosts(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("error requesting costs from plugin %s (limit %s): %w", pluginName, limit.request, err)
	}
	return resp.Resps, nil
}

// stopPlugin ends the plugin process. client.Kill first asks the plugin to shut down,
// and waits for the reply for as long as the process lives, so a plugin that has
// stopped responding is killed once the grace period is over.
func stopPlugin(client *plugin.Client, cmd *exec.Cmd) {
	// nil if the plugin never started
	if process := cmd.Process; process != nil {
		timer := time.AfterFunc(pluginStopGracePeriod, func() { _ = process.Kill() })
		defer timer.Stop()
	}
	client.Kill()
}
