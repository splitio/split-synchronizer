package conf

import (
	"flag"
	"os"
	"strings"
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

	PopulateFromExplicitArguments(target, ArgMap{"f2": common.StringRef("CLI")})
	if target.F2 != "CLI" {
		t.Error("expected explicit CLI argument to override environment. Got: ", target.F2)
	}
}

func TestDefaultValuedOverridesAreApplied(t *testing.T) {
	t.Setenv("SPLIT_TEST_F0", "42")
	t.Setenv("SPLIT_TEST_F1", "123")
	t.Setenv("SPLIT_TEST_F2", "HOLA")
	t.Setenv("SPLIT_TEST_F3", "false")
	t.Setenv("SPLIT_TEST_F4", "e1,e2")
	t.Setenv("SPLIT_TEST_FF1", "CHAU")
	t.Setenv("SPLIT_TEST_NEST_FF1", "CHAU")

	target := &someConf{
		F0: 100,
		F1: 999,
		F2: "custom",
		F3: true,
		F4: []string{"custom"},
		F5: nestedConf{F1: "custom"},
		F6: nestedConf{F1: "custom"},
	}
	if err := PopulateFromEnvironment(target, "SPLIT_TEST"); err != nil {
		t.Fatal(err)
	}
	if target.F0 != 42 || target.F1 != 123 || target.F2 != "HOLA" || target.F3 || len(target.F4) != 2 || target.F4[0] != "e1" || target.F4[1] != "e2" {
		t.Error("environment values equal to defaults were not applied: ", target)
	}
	if target.F5.F1 != "CHAU" || target.F6.F1 != "CHAU" {
		t.Error("nested environment values equal to defaults were not applied: ", target)
	}

	target.F1 = 999
	PopulateFromExplicitArguments(target, ArgMap{"f1": common.Int64Ref(123)})
	if target.F1 != 123 {
		t.Error("explicit CLI value equal to the default was not applied: ", target.F1)
	}
}

func TestParseCliArgsOnlyIncludesVisitedFlags(t *testing.T) {
	originalCommandLine := flag.CommandLine
	originalArgs := os.Args
	flag.CommandLine = flag.NewFlagSet("test", flag.ContinueOnError)
	os.Args = []string{"test", "-f1=123"}
	t.Cleanup(func() {
		flag.CommandLine = originalCommandLine
		os.Args = originalArgs
	})

	flags := ParseCliArgs(&someConf{})
	if len(flags.RawConfig) != 1 {
		t.Fatal("expected only the explicitly visited flag. Got: ", flags.RawConfig)
	}
	target := &someConf{F1: 999, F2: "custom"}
	PopulateFromExplicitArguments(target, flags.RawConfig)
	if target.F1 != 123 || target.F2 != "custom" {
		t.Error("visited default value was not applied or an unvisited flag overwrote config: ", target)
	}
}

func TestPopulateFromEnvironmentPreservesIntegerSyntax(t *testing.T) {
	t.Setenv("SPLIT_TEST_F0", "010")
	t.Setenv("SPLIT_TEST_F1", "0x20")

	target := &someConf{}
	if err := PopulateFromEnvironment(target, "SPLIT_TEST"); err != nil {
		t.Fatal(err)
	}
	if target.F0 != 8 {
		t.Error("expected zero-padded integer to retain octal semantics. Got: ", target.F0)
	}
	if target.F1 != 32 {
		t.Error("expected hexadecimal integer to retain base-0 semantics. Got: ", target.F1)
	}
}

func TestExportedArgumentFlowPreservesUnvisitedValues(t *testing.T) {
	originalCommandLine := flag.CommandLine
	originalArgs := os.Args
	flag.CommandLine = flag.NewFlagSet("test", flag.ContinueOnError)
	os.Args = []string{"test"}
	t.Cleanup(func() {
		flag.CommandLine = originalCommandLine
		os.Args = originalArgs
	})

	target := &someConf{F1: 999, F2: "custom", F3: true}
	argMap := MakeCliArgMapFor(target)
	flag.Parse()
	PopulateFromArguments(target, argMap)
	if target.F1 != 999 || target.F2 != "custom" || !target.F3 {
		t.Error("unvisited flags overwrote pre-populated values: ", target)
	}
}

func TestPopulateFromEnvironmentRejectsInvalidValues(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "SPLIT_TEST_F1", value: "not-an-integer", want: "base-0 integer"},
		{name: "SPLIT_TEST_F3", value: "not-a-boolean", want: "boolean"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(test.name, test.value)
			target := &someConf{}
			PopulateDefaults(target)
			err := PopulateFromEnvironment(target, "SPLIT_TEST")
			if err == nil {
				t.Fatalf("expected %s to be rejected", test.name)
			}
			for _, expected := range []string{test.name, test.value, test.want} {
				if !strings.Contains(err.Error(), expected) {
					t.Errorf("expected error to contain %q. Got: %v", expected, err)
				}
			}
		})
	}
}
