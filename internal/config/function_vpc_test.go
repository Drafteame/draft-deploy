package config

import (
	"slices"
	"testing"
)

func parseWithVPC(t *testing.T) *ServiceConfig {
	t.Helper()
	svc, err := Parse([]byte(`{"stage":"dev","name":"svc","alias":"live",
		"vpc":{"securityGroupIds":["sg-service"],"subnetIds":["subnet-service"]},
		"functions":{
			"inherits":{},
			"other":{"vpc":{"securityGroupIds":["sg-other"],"subnetIds":["subnet-other-a","subnet-other-b"]}},
			"outside":{"vpc":{"securityGroupIds":[],"subnetIds":[]}}
		}}`))
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestFunctionWithoutVPCInheritsTheServiceVPC(t *testing.T) {
	fn, err := parseWithVPC(t).ResolveFunction("inherits")
	if err != nil {
		t.Fatal(err)
	}
	if fn.VPC == nil || !slices.Equal(fn.VPC.SecurityGroupIDs, []string{"sg-service"}) || !slices.Equal(fn.VPC.SubnetIDs, []string{"subnet-service"}) {
		t.Fatalf("inherited VPC = %+v", fn.VPC)
	}
}

func TestFunctionVPCOverridesTheServiceVPC(t *testing.T) {
	fn, err := parseWithVPC(t).ResolveFunction("other")
	if err != nil {
		t.Fatal(err)
	}
	if fn.VPC == nil || !slices.Equal(fn.VPC.SecurityGroupIDs, []string{"sg-other"}) || !slices.Equal(fn.VPC.SubnetIDs, []string{"subnet-other-a", "subnet-other-b"}) {
		t.Fatalf("override VPC = %+v", fn.VPC)
	}
}

func TestFunctionWithEmptyVPCHasNoVPC(t *testing.T) {
	fn, err := parseWithVPC(t).ResolveFunction("outside")
	if err != nil {
		t.Fatal(err)
	}
	if fn.VPC == nil || len(fn.VPC.SecurityGroupIDs) != 0 || len(fn.VPC.SubnetIDs) != 0 {
		t.Fatalf("empty override must detach the function, got %+v", fn.VPC)
	}
}
