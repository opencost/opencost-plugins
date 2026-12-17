module github.com/opencost/opencost-plugins/pkg/plugins/fastly

go 1.22

require (
	github.com/hashicorp/go-plugin v1.6.0
	github.com/opencost/opencost-plugins/common v0.0.0
	github.com/opencost/opencost/core v0.0.0-20241201000000-000000000000
	golang.org/x/time v0.5.0
	google.golang.org/protobuf v1.33.0
)

replace github.com/opencost/opencost-plugins/common => ../../../pkg/common
