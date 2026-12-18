package conf

import (
	"flag"
	"fmt"
	"os"
	"reflect"
	"strings"
)

// PopulateFromEnvironment applies configuration values from environment variables using the CLI metadata.
func PopulateFromEnvironment(target interface{}, prefix string) error {
	registry := flag.NewFlagSet("environment", flag.ContinueOnError)
	allArguments := makeCliArgMapFor(target, registry)
	if err := populateEnvironmentArgsRecursive(reflect.ValueOf(target).Elem(), "", prefix, registry); err != nil {
		return err
	}
	argMap := make(ArgMap)
	registry.Visit(func(f *flag.Flag) {
		argMap[f.Name] = allArguments[f.Name]
	})
	PopulateFromExplicitArguments(target, argMap)
	return nil
}

func populateEnvironmentArgsRecursive(val reflect.Value, cliPrefix string, envPrefix string, registry *flag.FlagSet) error {
	for i := 0; i < val.NumField(); i++ {
		valueField := val.Field(i)
		typeField := val.Type().Field(i)
		tag := typeField.Tag

		if len(tag.Get(tagNested)) > 0 {
			nextPrefix := buildPrefix(cliPrefix, tag.Get(tagCliPrefix))
			if err := populateEnvironmentArgsRecursive(valueField, nextPrefix, envPrefix, registry); err != nil {
				return err
			}
		}

		cliArgName := tag.Get(tagCliArgName)
		if len(cliArgName) == 0 {
			continue
		}
		if len(cliPrefix) > 0 {
			cliArgName = fmt.Sprintf("%s-%s", cliPrefix, cliArgName)
		}

		envName := envPrefix + "_" + strings.ToUpper(strings.ReplaceAll(cliArgName, "-", "_"))
		raw, ok := os.LookupEnv(envName)
		if !ok {
			continue
		}

		if err := registry.Set(cliArgName, raw); err != nil {
			switch typeField.Type.String() {
			case typeInt, typeInt64:
				return fmt.Errorf("invalid %s value %q: expected base-0 integer: %w", envName, raw, err)
			case typeBool:
				return fmt.Errorf("invalid %s value %q: expected boolean (true/false): %w", envName, raw, err)
			default:
				return fmt.Errorf("invalid %s: %w", envName, err)
			}
		}
	}
	return nil
}
