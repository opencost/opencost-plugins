package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/opencost/opencost/core/pkg/model/pb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var testDay = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func response(costs ...*pb.CustomCost) *pb.CustomCostResponse {
	return &pb.CustomCostResponse{
		Domain: "openrouter",
		Start:  timestamppb.New(testDay),
		End:    timestamppb.New(testDay.Add(24 * time.Hour)),
		Costs:  costs,
	}
}

func cost(id string, billed float32) *pb.CustomCost {
	return &pb.CustomCost{Id: id, BilledCost: billed}
}

func TestValidate(t *testing.T) {
	edited := func(edit func(*pb.CustomCostResponse)) []*pb.CustomCostResponse {
		resp := response(cost("a", 1))
		edit(resp)
		return []*pb.CustomCostResponse{resp}
	}
	good := edited(func(*pb.CustomCostResponse) {})

	tests := []struct {
		name   string
		daily  []*pb.CustomCostResponse
		hourly []*pb.CustomCostResponse
		want   string // part of the error; empty for a pass
	}{
		{name: "good, with an empty hourly list", daily: good, hourly: []*pb.CustomCostResponse{}},
		{name: "good, with a day without usage", daily: []*pb.CustomCostResponse{response(), response(cost("a", 1))}},
		{name: "no daily responses", want: "no daily responses"},
		{name: "daily errors", daily: edited(func(r *pb.CustomCostResponse) { r.Errors = []string{"boom"} }), want: "boom"},
		{name: "hourly errors", daily: good, hourly: []*pb.CustomCostResponse{{Errors: []string{"boom"}}}, want: "boom"},
		{name: "wrong domain", daily: edited(func(r *pb.CustomCostResponse) { r.Domain = "openai" }), want: "domain"},
		{
			name: "not starting at midnight",
			daily: edited(func(r *pb.CustomCostResponse) {
				r.Start = timestamppb.New(testDay.Add(time.Hour))
				r.End = timestamppb.New(testDay.Add(25 * time.Hour))
			}),
			want: "not one UTC day",
		},
		{
			name:  "longer than a day",
			daily: edited(func(r *pb.CustomCostResponse) { r.End = timestamppb.New(testDay.Add(48 * time.Hour)) }),
			want:  "not one UTC day",
		},
		{name: "negative cost", daily: []*pb.CustomCostResponse{response(cost("a", 2), cost("b", -1))}, want: "negative cost"},
		{name: "empty ID", daily: []*pb.CustomCostResponse{response(cost("", 1))}, want: "without an ID"},
		{name: "repeated ID", daily: []*pb.CustomCostResponse{response(cost("a", 1)), response(cost("a", 1))}, want: "repeated ID"},
		{name: "zero total", daily: []*pb.CustomCostResponse{response()}, want: "total daily cost is zero"},
		{name: "hourly cost", daily: good, hourly: good, want: "daily only"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validate(tt.daily, tt.hourly)

			switch {
			case tt.want == "" && err != nil:
				t.Errorf("err = %v, want none", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("err = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

func TestUnmarshal(t *testing.T) {
	want := response(cost("a", 1))
	encoded, err := protojson.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	file, err := json.Marshal([]json.RawMessage{encoded})
	if err != nil {
		t.Fatal(err)
	}

	got, err := Unmarshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !proto.Equal(got[0], want) {
		t.Errorf("got %v, want %v", got, want)
	}

	for _, bad := range []string{`not JSON`, `[{"costs":1}]`} {
		if _, err := Unmarshal([]byte(bad)); err == nil {
			t.Errorf("Unmarshal(%q) passed", bad)
		}
	}
}
