package config

import (
	"slices"
	"testing"
)

func parseStage(t *testing.T, stage string) *ServiceConfig {
	t.Helper()
	svc, err := Parse([]byte(`{"stage":"` + stage + `","name":"svc","alias":"live","functions":{
		"api":{},
		"valkeyload":{"enabled":{"dev":true,"prod":false,"nowhere":false}},
		"nightly":{"enabled":{"dev":false}}
	}}`))
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func keys(s *ServiceConfig) []string {
	var out []string
	for k := range s.Functions {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestParseSkipsFunctionsDisabledForTheStage(t *testing.T) {
	dev := parseStage(t, "dev")
	if got := keys(dev); !slices.Equal(got, []string{"api", "valkeyload"}) {
		t.Fatalf("dev functions = %v", got)
	}
	if !slices.Equal(dev.Skipped, []string{"nightly"}) || !dev.IsSkipped("nightly") || dev.IsSkipped("api") {
		t.Fatalf("dev skipped = %v", dev.Skipped)
	}
	prod := parseStage(t, "prod")
	if got := keys(prod); !slices.Equal(got, []string{"api", "nightly"}) {
		t.Fatalf("prod functions = %v", got)
	}
	if !slices.Equal(prod.Skipped, []string{"valkeyload"}) {
		t.Fatalf("prod skipped = %v", prod.Skipped)
	}
	// A stage the map does not name means enabled; unknown stage keys are ignored.
	feature := parseStage(t, "feature")
	if len(feature.Skipped) != 0 || len(feature.Functions) != 3 {
		t.Fatalf("feature: functions %v skipped %v", keys(feature), feature.Skipped)
	}
}

func TestResolveFunctionOfASkippedFunctionIsNotFound(t *testing.T) {
	dev := parseStage(t, "dev")
	if _, err := dev.ResolveFunction("nightly"); err == nil {
		t.Fatal("a disabled function must not resolve")
	}
	if err := dev.SkippedError("nightly"); err == nil {
		t.Fatal("no error")
	}
}
