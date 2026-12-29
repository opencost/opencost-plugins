// A plugin for the harness tests. Its config picks how it misbehaves.
package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/opencost/opencost/core/pkg/model/pb"
	ocplugin "github.com/opencost/opencost/core/pkg/plugin"
	"google.golang.org/grpc"
)

// hang is how long a stuck plugin lasts, so that one left behind ends by itself.
// It is far longer than the tests wait, so it never ends while one is watching.
const hang = 10 * time.Minute

type config struct {
	Mode    string `json:"mode"`
	PIDFile string `json:"pidFile"`
}

type source struct{ mode string }

func (s source) GetCustomCosts(req *pb.CustomCostRequest) []*pb.CustomCostResponse {
	switch s.mode {
	case "hang-request":
		time.Sleep(hang)
	case "freeze-request":
		freeze()
	case "crash-request":
		os.Exit(1)
	}
	return []*pb.CustomCostResponse{{Domain: "fake", Start: req.Start}}
}

// freeze stops the whole process, so nothing in it answers any more.
func freeze() {
	if err := syscall.Kill(os.Getpid(), syscall.SIGSTOP); err != nil {
		log.Fatalf("stopping: %s", err)
	}
	time.Sleep(hang)
}

// freezeOnShutdown answers requests as usual, then freezes when the host asks the
// plugin to shut down, which it only does once it has the reply. The marker file
// shows that this happened.
func freezeOnShutdown(marker string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if info.FullMethod == "/plugin.GRPCController/Shutdown" {
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				log.Fatalf("writing marker: %s", err)
			}
			freeze()
		}
		return handler(ctx, req)
	}
}

func main() {
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		log.Fatalf("reading config: %s", err)
	}
	var c config
	if err := json.Unmarshal(data, &c); err != nil {
		log.Fatalf("parsing config: %s", err)
	}
	if err := os.WriteFile(c.PIDFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		log.Fatalf("writing pid: %s", err)
	}

	switch c.Mode {
	case "hang-start":
		time.Sleep(hang)
		return
	case "exit":
		return
	}

	server := plugin.DefaultGRPCServer
	if c.Mode == "freeze-shutdown" {
		server = func(opts []grpc.ServerOption) *grpc.Server {
			return grpc.NewServer(append(opts, grpc.UnaryInterceptor(freezeOnShutdown(c.PIDFile+".frozen")))...)
		}
	}

	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: plugin.HandshakeConfig{
			ProtocolVersion:  1,
			MagicCookieKey:   "PLUGIN_NAME",
			MagicCookieValue: "fake",
		},
		Plugins:    map[string]plugin.Plugin{"CustomCostSource": &ocplugin.CustomCostPlugin{Impl: source{mode: c.Mode}}},
		GRPCServer: server,
	})
}
