package deploy

import (
	"slices"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
)

func serviceFor(t *testing.T, stage string) *config.ServiceConfig {
	t.Helper()
	svc, err := config.Parse([]byte(`{"stage":"` + stage + `","name":"svc","alias":"live","functions":{
		"api":{},"valkeyload":{"enabled":{"dev":true,"prod":false}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestSelectFunctionsLeavesOutTheFunctionsDisabledForTheStage(t *testing.T) {
	got, err := selectFunctions(serviceFor(t, "prod"), "")
	if err != nil || !slices.Equal(got, []string{"api"}) {
		t.Fatalf("prod: %v, %v", got, err)
	}
	got, err = selectFunctions(serviceFor(t, "dev"), "")
	if err != nil || !slices.Equal(got, []string{"api", "valkeyload"}) {
		t.Fatalf("dev: %v, %v", got, err)
	}
}

func TestSelectFunctionRefusesADisabledFunction(t *testing.T) {
	_, err := selectFunctions(serviceFor(t, "prod"), "valkeyload")
	if err == nil || !strings.Contains(err.Error(), "disabled for stage") {
		t.Fatalf("err = %v", err)
	}
	if got, err := selectFunctions(serviceFor(t, "dev"), "valkeyload"); err != nil || len(got) != 1 {
		t.Fatalf("enabled in dev: %v, %v", got, err)
	}
}
