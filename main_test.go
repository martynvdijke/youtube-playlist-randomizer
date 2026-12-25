package main

import (
	"testing"
)

func TestFindClientSecret(t *testing.T) {
	t.Run("finds existing file", func(t *testing.T) {
		path := findClientSecret()
		if path == "" {
			t.Error("expected non-empty path")
		}
	})
}

func TestEnvTruthy(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "yes", "Yes", " enabled ", "enabled"} {
		if !envTruthy(v) {
			t.Errorf("envTruthy(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"", "0", "false", "no", "disabled", "on", "2", "truee"} {
		if envTruthy(v) {
			t.Errorf("envTruthy(%q) = true, want false", v)
		}
	}
}
