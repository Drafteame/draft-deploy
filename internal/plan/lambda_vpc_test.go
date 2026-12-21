package plan

import (
	"reflect"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

func TestNormalizeVPCTreatsNoVPCAsNil(t *testing.T) {
	if got := normalizeVPC(nil); got != nil {
		t.Fatalf("nil VPC = %v", got)
	}
	if got := normalizeVPC(&config.VPCConfig{}); got != nil {
		t.Fatalf("empty VPC must equal no VPC, got %v", got)
	}
	a := normalizeVPC(&config.VPCConfig{SecurityGroupIDs: []string{"sg-1"}, SubnetIDs: []string{"subnet-b", "subnet-a"}})
	b := normalizeVPC(&config.VPCConfig{SecurityGroupIDs: []string{"sg-1"}, SubnetIDs: []string{"subnet-a", "subnet-b"}})
	if !reflect.DeepEqual(a, b) || a == nil {
		t.Fatalf("same VPC in another order must be equal: %v vs %v", a, b)
	}
}
