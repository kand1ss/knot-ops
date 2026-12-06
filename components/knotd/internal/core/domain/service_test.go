package domain

import (
	"testing"

	"github.com/kand1ss/knot-ops/components/knotd/internal/core/values"
)

func TestServiceSpec_Clone(t *testing.T) {
	original := ServiceSpec{
		Name:    "api",
		Depends: []values.ServiceName{"database"},
		Env: map[string]string{
			"MODE": "production",
		},
	}

	clone := original.Clone()

	clone.Depends[0] = "redis"
	clone.Env["MODE"] = "development"
	clone.Env["NEW"] = "value"

	if original.Depends[0] != "database" {
		t.Fatal("original Depends was modified")
	}

	if original.Env["MODE"] != "production" {
		t.Fatal("original Env was modified")
	}

	if _, exists := original.Env["NEW"]; exists {
		t.Fatal("original Env contains a key added to clone")
	}
}

func TestServiceSpec_CloneNilFields(t *testing.T) {
	original := ServiceSpec{
		Name: "api",
	}

	clone := original.Clone()

	if clone.Depends != nil {
		t.Fatalf("Depends = %#v, want nil", clone.Depends)
	}

	if clone.Env != nil {
		t.Fatalf("Env = %#v, want nil", clone.Env)
	}
}
