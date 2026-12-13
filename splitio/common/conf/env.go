package conf

import (
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
)

// PopulateFromEnvironment applies configuration values from environment variables using the CLI metadata.
func PopulateFromEnvironment(target interface{}, prefix string) error {
	argMap := make(ArgMap)
	if err := populateEnvironmentArgsRecursive(reflect.ValueOf(target).Elem(), "", prefix, argMap); err != nil {
		return err
	}
	PopulateFromArguments(target, argMap)
	return nil
}

func populateEnvironmentArgsRecursive(val reflect.Value, cliPrefix string, envPrefix string, argMap ArgMap) error {
	for i := 0; i < val.NumField(); i++ {
		valueField := val.Field(i)
		typeField := val.Type().Field(i)
		tag := typeField.Tag

		if len(tag.Get(tagNested)) > 0 {
			nextPrefix := buildPrefix(cliPrefix, tag.Get(tagCliPrefix))
			if err := populateEnvironmentArgsRecursive(valueField, nextPrefix, envPrefix, argMap); err != nil {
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

		switch typeField.Type.String() {
		case typeString, typeStringSlice:
			value := raw
			argMap[cliArgName] = &value
		case typeInt, typeInt64:
			value, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return fmt.Errorf("invalid %s: %w", envName, err)
			}
			argMap[cliArgName] = &value
		case typeBool:
			value, err := strconv.ParseBool(raw)
			if err != nil {
				return fmt.Errorf("invalid %s: %w", envName, err)
			}
			argMap[cliArgName] = &value
		}
	}
	return nil
}
