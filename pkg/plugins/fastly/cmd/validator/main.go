package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/opencost/opencost-plugins/pkg/common/config"
	fastlyplugin "github.com/opencost/opencost-plugins/pkg/plugins/fastly/fastlyplugin"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "usage: %s <config-file>\n", os.Args[0])
		os.Exit(1)
	}

	configFile := os.Args[1]

	data, err := os.ReadFile(configFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading config file: %v\n", err)
		os.Exit(1)
	}

	var fastlyConfig fastlyplugin.FastlyConfig
	if err := json.Unmarshal(data, &fastlyConfig); err != nil {
		fmt.Fprintf(os.Stderr, "error unmarshaling config: %v\n", err)
		os.Exit(1)
	}

	if fastlyConfig.APIToken == "" {
		fmt.Fprintf(os.Stderr, "fastly_api_token is required\n")
		os.Exit(1)
	}

	fmt.Println("Fastly config validation passed")
	fmt.Printf("Log level: %s\n", fastlyConfig.LogLevel)
}
