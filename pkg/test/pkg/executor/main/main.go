package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/hashicorp/go-multierror"
	harness "github.com/opencost/opencost-plugins/pkg/test/pkg/harness"
	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/model/pb"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// errMissingConfig marks a plugin that was skipped rather than failed.
var errMissingConfig = errors.New("missing config")

// deps holds everything the harness reaches outside itself for, so tests can replace it.
type deps struct {
	pluginsDir string
	getenv     func(string) string
	invoke     func(pathToConfig, pathToPluginSrc string, req *pb.CustomCostRequest) ([]*pb.CustomCostResponse, error)
	validate   func(validatorPath, hourlyPath, dailyPath string) error
	now        func() time.Time
}

type results struct {
	passed, skipped, failed []string
	failures                error
}

func main() {
	os.Exit(execute(os.Args[1:], deps{
		getenv:   os.Getenv,
		invoke:   harness.InvokePlugin,
		validate: invokeValidator,
		now:      time.Now,
	}))
}

// execute runs the command and returns the process exit code.
func execute(args []string, d deps) int {
	var plugins []string

	var rootCmd = &cobra.Command{
		Use:   "plugin-harness",
		Short: "A test harness for opencost plugins",
		Long:  `This program will invoke each plugin in turn, and will confirm no errors, and that the returned costs are non-zero.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// flags parsed fine, so a failure from here on is not a usage error
			cmd.SilenceUsage = true

			log.Info("running opencost plugin integration test harness")
			log.Info("this program will invoke each plugin in turn, and then will call a validator to confirm the results.")
			log.Info("it is up to plugin implementors to ensure that their plugins edge cases are covered by unit tests.")
			log.Info("this harness requires the JSON config for each plugin to be present in secret env vars")

			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("error getting current working directory: %w", err)
			}
			log.Infof("current working directory: %s", cwd)
			d.pluginsDir = cwd + "/pkg/plugins"

			return run(plugins, d)
		},
	}

	rootCmd.Flags().StringSliceVarP(&plugins, "plugins", "p", []string{}, "List of plugins to test (comma-separated)")
	rootCmd.SetArgs(args)

	// cobra prints the error itself
	if err := rootCmd.Execute(); err != nil {
		return 1
	}
	return 0
}

// run tests every plugin, logs one summary and reports whether the run failed.
func run(plugins []string, d deps) error {
	r := runPlugins(plugins, d)
	log.Infof("summary: passed=%v skipped=%v failed=%v", r.passed, r.skipped, r.failed)
	return r.err()
}

func runPlugins(plugins []string, d deps) results {
	var r results

	// for each plugin given via a flag
	for _, plugin := range plugins {
		plugin = strings.TrimSpace(plugin)
		if plugin == "" {
			continue
		}
		log.Infof("Testing plugin: %s", plugin)

		err := testPlugin(plugin, d)
		switch {
		case errors.Is(err, errMissingConfig):
			log.Warnf("skipping plugin %s: %s", plugin, err)
			// GitHub Actions annotation, so a skip shows up on a green run
			fmt.Printf("::warning::plugin %s was skipped: %s is not set\n", plugin, envVarName(plugin))
			r.skipped = append(r.skipped, plugin)
		case err != nil:
			log.Errorf("plugin %s failed: %s", plugin, err)
			r.failed = append(r.failed, plugin)
			r.failures = multierror.Append(r.failures, fmt.Errorf("error testing plugin %s: %w", plugin, err))
		default:
			r.passed = append(r.passed, plugin)
		}
	}

	return r
}

func (r results) err() error {
	if r.failures != nil {
		return fmt.Errorf("TESTS FAILED: %w", r.failures)
	}
	// a run that tested nothing must not look green
	if len(r.passed) == 0 && len(r.skipped) > 0 {
		return fmt.Errorf("TESTS FAILED: nothing tested, every requested plugin was skipped: %v", r.skipped)
	}
	return nil
}

func envVarName(plugin string) string {
	return fmt.Sprintf("%s_CONFIG", strings.ReplaceAll(strings.ToUpper(plugin), "-", "_"))
}

// testPlugin invokes one plugin and its validator. Its temp files are removed before it returns.
func testPlugin(plugin string, d deps) error {
	// write the config in PLUGIN_NAME_CONFIG out to a file
	envVar := envVarName(plugin)
	config := d.getenv(envVar)
	if len(config) == 0 {
		return fmt.Errorf("%w: %s is not set", errMissingConfig, envVar)
	}

	// the harness reads the plugin name from the file name, up to the first "_"
	configFile, err := writeTemp(fmt.Sprintf("%s_config.json", plugin), []byte(config))
	if err != nil {
		return fmt.Errorf("error writing config file: %w", err)
	}
	defer removeTemp(configFile)

	pluginPath := d.pluginsDir + "/" + plugin

	// request usage for last week in daily increments
	// UTC, because Truncate cuts on UTC days and local date arithmetic shifts with DST
	now := d.now().UTC()
	windowStart := now.AddDate(0, 0, -7).Truncate(24 * time.Hour)
	windowEnd := now.Add(24 * time.Hour).Truncate(24 * time.Hour)
	// invoke plugin via harness
	respDaily, err := getResponse(d, pluginPath, configFile, windowStart, windowEnd, 24*time.Hour)
	if err != nil {
		return fmt.Errorf("error getting daily costs: %w", err)
	}

	// request usage for 3 days ago in hourly increments
	now = d.now().UTC()
	windowStart = now.AddDate(0, 0, -4).Truncate(24 * time.Hour)
	windowEnd = now.AddDate(0, 0, -3).Truncate(24 * time.Hour)
	// invoke plugin via harness
	respHourly, err := getResponse(d, pluginPath, configFile, windowStart, windowEnd, 1*time.Hour)
	if err != nil {
		return fmt.Errorf("error getting hourly costs: %w", err)
	}

	// call validator if implemented
	validator := validatorPath(pluginPath)
	if validator == "" {
		log.Infof("no validator found for plugin %s. Consider implementing a validator to improve the quality of the integration tests", plugin)
		return nil
	}
	return validateResponses(d, plugin, validator, respHourly, respDaily)
}

// validateResponses hands both responses to the validator as files.
func validateResponses(d deps, plugin, validator string, respHourly, respDaily []*pb.CustomCostResponse) error {
	hourlyFile, err := writeResponse(fmt.Sprintf("%s_hourly_response_*.pb", plugin), respHourly)
	if err != nil {
		return fmt.Errorf("error writing hourly response: %w", err)
	}
	defer removeTemp(hourlyFile)

	dailyFile, err := writeResponse(fmt.Sprintf("%s_daily_response_*.pb", plugin), respDaily)
	if err != nil {
		return fmt.Errorf("error writing daily response: %w", err)
	}
	defer removeTemp(dailyFile)

	return d.validate(validator, hourlyFile, dailyFile)
}

func writeResponse(pattern string, resp []*pb.CustomCostResponse) (string, error) {
	data, err := marshal(resp)
	if err != nil {
		return "", fmt.Errorf("error marshalling response: %w", err)
	}
	return writeTemp(pattern, data)
}

// writeTemp writes data to a new temp file that the caller must remove.
// Nothing is left behind if it returns an error.
func writeTemp(pattern string, data []byte) (string, error) {
	file, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}

	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		removeTemp(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func removeTemp(path string) {
	if err := os.Remove(path); err != nil {
		log.Warnf("error removing temp file %s: %s", path, err)
	}
}

func invokeValidator(validatorPath, hourlyPath, dailyPath string) error {
	// invoke validator

	// Create the command with the given arguments
	cmd := exec.Command("go", "run", validatorPath, dailyPath, hourlyPath)

	// Run the command and capture the output
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("error running validator command: %s, output: %s", err, output)
	}

	// Print the output of the command
	fmt.Printf("Validator output:\n%s\n", output)
	return nil
}

func marshal(protoResps []*pb.CustomCostResponse) ([]byte, error) {
	raw := make([]json.RawMessage, len(protoResps))
	for i, p := range protoResps {
		r, err := protojson.Marshal(p)
		if err != nil {
			return nil, err
		}
		raw[i] = r
	}

	return json.Marshal(raw)
}

func validatorPath(plugin string) string {
	path := plugin + "/cmd/validator/main/main.go"
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return ""
	}
	return path
}

func getResponse(d deps, pluginPath, pathToConfigFile string, windowStart, windowEnd time.Time, step time.Duration) ([]*pb.CustomCostResponse, error) {

	// invoke plugin via harness
	pluginFile := pluginPath + "/cmd/main/main.go"

	req := pb.CustomCostRequest{
		Start:      timestamppb.New(windowStart),
		End:        timestamppb.New(windowEnd),
		Resolution: durationpb.New(step),
	}
	return d.invoke(pathToConfigFile, pluginFile, &req)
}
