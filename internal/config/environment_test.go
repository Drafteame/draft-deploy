package config

import "testing"

func TestStageHelpers(t *testing.T) {
	for _, stage := range []string{"prod", "production", " PRODUCTION "} {
		if !IsProd(stage) || !IsProductive(stage) {
			t.Errorf("%q should be productive", stage)
		}
	}
	for _, stage := range []string{"dev", "development", " DEV "} {
		if !IsDev(stage) {
			t.Errorf("%q should be dev", stage)
		}
	}
	if IsProd("staging") || IsDev("staging") || IsProductive("staging") {
		t.Fatal("staging should not match")
	}
}

func TestDeploySource(t *testing.T) {
	if !IsCI(DeploySourceCI) {
		t.Fatal("expected CI source")
	}
	if IsCI(DeploySourceLocal) {
		t.Fatal("local source must not be CI")
	}
	if got, err := ParseDeploySource("CI"); err != nil || got != DeploySourceCI {
		t.Fatalf("parsed source = %q, err=%v", got, err)
	}
}
