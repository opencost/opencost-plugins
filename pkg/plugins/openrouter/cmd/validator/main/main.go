package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/opencost/opencost/core/pkg/model/pb"
	"google.golang.org/protobuf/encoding/protojson"
)

// The test harness runs this with the plugin's daily and hourly responses.
func main() {
	if len(os.Args) < 3 {
		fmt.Println("Usage: validator <path-to-daily-protobuf-file> <path-to-hourly-protobuf-file>")
		os.Exit(1)
	}

	dailyData, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Printf("Error reading daily protobuf file: %v\n", err)
		os.Exit(1)
	}

	daily, err := Unmarshal(dailyData)
	if err != nil {
		fmt.Printf("Error unmarshalling daily protobuf data: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Successfully unmarshalled %d daily custom cost responses\n", len(daily))

	hourlyData, err := os.ReadFile(os.Args[2])
	if err != nil {
		fmt.Printf("Error reading hourly protobuf file: %v\n", err)
		os.Exit(1)
	}

	hourly, err := Unmarshal(hourlyData)
	if err != nil {
		fmt.Printf("Error unmarshalling hourly protobuf data: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Successfully unmarshalled %d hourly custom cost responses\n", len(hourly))

	if err := validate(daily, hourly); err != nil {
		fmt.Printf("Validation failed:\n%v\n", err)
		os.Exit(1)
	}
	fmt.Println("Validation successful")
}

func validate(daily, hourly []*pb.CustomCostResponse) error {
	if len(daily) == 0 {
		return errors.New("no daily responses from the openrouter plugin")
	}

	var errs []error
	var total float32
	seenIDs := map[string]bool{}

	for _, resp := range daily {
		start, end := resp.GetStart().AsTime(), resp.GetEnd().AsTime()
		if len(resp.Errors) > 0 {
			errs = append(errs, fmt.Errorf("daily response for %s has errors: %v", start, resp.Errors))
		}
		if resp.Domain != "openrouter" {
			errs = append(errs, fmt.Errorf("daily response for %s has domain %q", start, resp.Domain))
		}
		if !start.Equal(start.Truncate(24*time.Hour)) || end.Sub(start) != 24*time.Hour {
			errs = append(errs, fmt.Errorf("window %s to %s is not one UTC day", start, end))
		}

		for _, cost := range resp.Costs {
			total += cost.GetBilledCost()
			switch {
			case cost.GetBilledCost() < 0:
				errs = append(errs, fmt.Errorf("negative cost: %v", cost))
			case cost.GetId() == "":
				errs = append(errs, fmt.Errorf("cost without an ID: %v", cost))
			case seenIDs[cost.GetId()]:
				errs = append(errs, fmt.Errorf("repeated ID %q", cost.GetId()))
			}
			seenIDs[cost.GetId()] = true
		}
	}

	// The harness promises an account with usage in the last 7 days.
	if total == 0 {
		errs = append(errs, errors.New("total daily cost is zero"))
	}

	for _, resp := range hourly {
		if len(resp.Errors) > 0 {
			errs = append(errs, fmt.Errorf("hourly response has errors: %v", resp.Errors))
		}
		if len(resp.Costs) > 0 {
			errs = append(errs, errors.New("hourly response has costs, but the plugin is daily only"))
		}
	}

	return errors.Join(errs...)
}

func Unmarshal(data []byte) ([]*pb.CustomCostResponse, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	protoResps := make([]*pb.CustomCostResponse, len(raw))
	for i, r := range raw {
		p := &pb.CustomCostResponse{}
		if err := protojson.Unmarshal(r, p); err != nil {
			return nil, err
		}
		protoResps[i] = p
	}

	return protoResps, nil
}
