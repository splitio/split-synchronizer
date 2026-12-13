package conf

import (
	"testing"

	"github.com/splitio/go-toolkit/v5/common"
)

func TestPopulateFromEnvironment(t *testing.T) {
	t.Setenv("SPLIT_TEST_F0", "100")
	t.Setenv("SPLIT_TEST_F1", "456")
	t.Setenv("SPLIT_TEST_F2", "HOLA2")
	t.Setenv("SPLIT_TEST_F3", "true")
	t.Setenv("SPLIT_TEST_F4", "e3,e4")
	t.Setenv("SPLIT_TEST_FF1", "CHAU2")
	t.Setenv("SPLIT_TEST_NEST_FF1", "CHAU3")

	target := &someConf{}
	PopulateDefaults(target)
	if err := PopulateFromEnvironment(target, "SPLIT_TEST"); err != nil {
		t.Fatal(err)
	}

	if target.F0 != 100 {
		t.Error("expected F0 == 100. Got: ", target.F0)
	}
	if target.F1 != 456 {
		t.Error("expected F1 == 456. Got: ", target.F1)
	}
	if target.F2 != "HOLA2" {
		t.Error("expected F2 == HOLA2. Got: ", target.F2)
	}
	if !target.F3 {
		t.Error("expected F3 == true")
	}
	if len(target.F4) != 2 || target.F4[0] != "e3" || target.F4[1] != "e4" {
		t.Error("expected F4 == [e3,e4]. Got: ", target.F4)
	}
	if target.F5.F1 != "CHAU2" {
		t.Error("expected F5.F1 == CHAU2. Got: ", target.F5.F1)
	}
	if target.F6.F1 != "CHAU3" {
		t.Error("expected F6.F1 == CHAU3. Got: ", target.F6.F1)
	}

	PopulateFromArguments(target, ArgMap{"f2": common.StringRef("CLI")})
	if target.F2 != "CLI" {
		t.Error("expected explicit CLI argument to override environment. Got: ", target.F2)
	}
}

func TestPopulateFromEnvironmentRejectsInvalidValues(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
	}{
		{name: "SPLIT_TEST_F1", value: "not-an-integer"},
		{name: "SPLIT_TEST_F3", value: "not-a-boolean"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(test.name, test.value)
			target := &someConf{}
			PopulateDefaults(target)
			if err := PopulateFromEnvironment(target, "SPLIT_TEST"); err == nil {
				t.Fatalf("expected %s to be rejected", test.name)
			}
		})
	}
}
