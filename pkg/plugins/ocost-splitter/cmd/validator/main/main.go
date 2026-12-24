package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/hashicorp/go-multierror"
	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/model/pb"
	"google.golang.org/protobuf/encoding/protojson"
)

// the validator is designed to allow plugin implementors to validate their plugin information
// as called by the central test harness.
// this avoids having to ask folks to re-implement the test harness over again for each plugin

// the integration test harness provides a path to a protobuf file for each window
// the validator can then read that in and further validate the response data
// using the domain knowledge of each plugin author
func main() {

	// first arg is the path to the daily protobuf file
	if len(os.Args) < 3 {
		fmt.Println("Usage: validator <path-to-daily-protobuf-file> <path-to-hourly-protobuf-file>")
		os.Exit(1)
	}

	dailyProtobufFilePath := os.Args[1]

	// read in the protobuf file
	data, err := os.ReadFile(dailyProtobufFilePath)
	if err != nil {
		fmt.Printf("Error reading daily protobuf file: %v\n", err)
		os.Exit(1)
	}

	dailyCustomCostResponses, err := Unmarshal(data)
	if err != nil {
		fmt.Printf("Error unmarshalling daily protobuf data: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Successfully unmarshalled %d daily custom cost responses\n", len(dailyCustomCostResponses))

	// second arg is the path to the hourly protobuf file
	hourlyProtobufFilePath := os.Args[2]

	data, err = os.ReadFile(hourlyProtobufFilePath)
	if err != nil {
		fmt.Printf("Error reading hourly protobuf file: %v\n", err)
		os.Exit(1)
	}

	// read in the protobuf file
	hourlyCustomCostResponses, err := Unmarshal(data)
	if err != nil {
		fmt.Printf("Error unmarshalling hourly protobuf data: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Successfully unmarshalled %d hourly custom cost responses\n", len(hourlyCustomCostResponses))

	// validate the custom cost response data
	isvalid := validate(dailyCustomCostResponses, hourlyCustomCostResponses)
	if !isvalid {
		os.Exit(1)
	} else {
		fmt.Println("Validation successful")
	}
}

func validate(respDaily, respHourly []*pb.CustomCostResponse) bool {
	var errs *multierror.Error

	if len(respDaily) == 0 {
		log.Errorf("no daily response received from ocost-splitter plugin")
		errs = multierror.Append(errs, fmt.Errorf("no daily response"))
	}

	if len(respHourly) == 0 {
		log.Errorf("no hourly response received from ocost-splitter plugin")
		errs = multierror.Append(errs, fmt.Errorf("no hourly response"))
	}

	for _, resp := range respDaily {
		if resp == nil {
			errs = multierror.Append(errs, fmt.Errorf("nil daily response"))
			continue
		}
		if resp.Domain != "ocost-splitter" {
			errs = multierror.Append(errs, fmt.Errorf("unexpected domain in daily response: %s", resp.Domain))
		}
		if resp.CostSource != "cost_splitting" {
			errs = multierror.Append(errs, fmt.Errorf("unexpected cost source in daily response: %s", resp.CostSource))
		}
	}

	for _, resp := range respHourly {
		if resp == nil {
			errs = multierror.Append(errs, fmt.Errorf("nil hourly response"))
			continue
		}
		if resp.Domain != "ocost-splitter" {
			errs = multierror.Append(errs, fmt.Errorf("unexpected domain in hourly response: %s", resp.Domain))
		}
		if resp.CostSource != "cost_splitting" {
			errs = multierror.Append(errs, fmt.Errorf("unexpected cost source in hourly response: %s", resp.CostSource))
		}
	}

	if errs.ErrorOrNil() != nil {
		fmt.Printf("Validation errors: %v\n", errs)
		return false
	}

	fmt.Println("Validation successful")
	return true
}

// Unmarshal reads protojson data into CustomCostResponse slice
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
