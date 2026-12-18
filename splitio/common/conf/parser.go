package conf

import (
	"flag"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

const (
	tagNested      = "s-nested"
	tagDefault     = "s-def"
	tagCliArgName  = "s-cli"
	tagCliPrefix   = "s-cli-prefix"
	tagDescription = "s-desc"

	typeString      = "string"
	typeStringSlice = "[]string"
	typeInt         = "int"
	typeInt64       = "int64"
	typeBool        = "bool"
)

// MakeCliArgMapFor returns a list of cli parameter struct
func MakeCliArgMapFor(source interface{}) ArgMap {
	return makeCliArgMapFor(source, flag.CommandLine)
}

func makeCliArgMapFor(source interface{}, registry *flag.FlagSet) ArgMap {
	val := reflect.ValueOf(source).Elem()
	return cliParametersRecursive(val, "", registry)
}

// PopulateDefaults iterates the passed structure and populates the fields with the value defined in the `s-def` tag
func PopulateDefaults(target interface{}) error {
	var configDataReflection = reflect.ValueOf(target).Elem()
	loadDefaultValuesRecursive(configDataReflection)
	return nil
}

// PopulateFromArguments applies values that differ from their registered defaults.
func PopulateFromArguments(target interface{}, argMap ArgMap) {
	populateFromArgsRecursive(reflect.ValueOf(target).Elem(), argMap, "", false)
}

// PopulateFromExplicitArguments applies every supplied value, including values equal to defaults.
func PopulateFromExplicitArguments(target interface{}, argMap ArgMap) {
	populateFromArgsRecursive(reflect.ValueOf(target).Elem(), argMap, "", true)
}

// ArgMap is a type alias used to hold values parsed from CLI arguments, used to populate a config structure
type ArgMap map[string]interface{}

func (m ArgMap) getBool(name string) (bool, bool) {
	v, isPresent := m[name]
	if !isPresent {
		return false, false
	}

	asBoolPointer, ok := v.(*bool)
	if !ok || asBoolPointer == nil {
		return false, false
	}

	return *asBoolPointer, true
}

func (m ArgMap) getString(name string) (string, bool) {
	v, isPresent := m[name]
	if !isPresent {
		return "", false
	}

	asStrPointer, ok := v.(*string)
	if !ok || asStrPointer == nil {
		return "", false
	}

	return *asStrPointer, true
}

func (m ArgMap) getInt64(name string) (int64, bool) {
	v, isPresent := m[name]
	if !isPresent {
		return 0, false
	}

	switch asInt := v.(type) {
	case *int8:
		if asInt == nil {
			return 0, false
		}
		return int64(*asInt), true
	case *uint8:
		if asInt == nil {
			return 0, false
		}
		return int64(*asInt), true
	case *int16:
		if asInt == nil {
			return 0, false
		}
		return int64(*asInt), true
	case *uint16:
		if asInt == nil {
			return 0, false
		}
		return int64(*asInt), true
	case *int32:
		if asInt == nil {
			return 0, false
		}
		return int64(*asInt), true
	case *uint32:
		if asInt == nil {
			return 0, false
		}
		return int64(*asInt), true
	case *int64:
		if asInt == nil {
			return 0, false
		}
		return int64(*asInt), true
	case *uint64:
		if asInt == nil {
			return 0, false
		}
		return int64(*asInt), true
	}
	return 0, false
}

func (m ArgMap) getStringSlice(name string) ([]string, bool) {
	v, isPresent := m[name]
	if !isPresent {
		return nil, false
	}

	asStrPointer, ok := v.(*string)
	if !ok || asStrPointer == nil {
		return nil, false
	}

	return strings.Split(*asStrPointer, ","), true
}

func loadDefaultValuesRecursive(val reflect.Value) {
	for i := 0; i < val.NumField(); i++ {
		valueField := val.Field(i)
		typeField := val.Type().Field(i)
		tag := typeField.Tag

		// Handle nested structs
		if len(tag.Get(tagNested)) > 0 {
			loadDefaultValuesRecursive(valueField)
		}

		// load node
		def := tag.Get(tagDefault)
		if len(def) <= 0 {
			continue
		}
		attributeType := fmt.Sprintf("%s", typeField.Type)
		switch attributeType {
		case typeString:
			val.Field(i).SetString(def)
		case typeStringSlice:
			auxSlice := defaultStringSliceFromString(def)
			rval := reflect.MakeSlice(typeField.Type, len(auxSlice), cap(auxSlice))
			for idx, v := range auxSlice {
				rval.Index(idx).SetString(v)
			}
			val.Field(i).Set(rval)
		case typeInt, typeInt64:
			val.Field(i).SetInt(defaultInt64FromString(def))
		case typeBool:
			val.Field(i).SetBool(defaultBoolFromString(def))
		}
	}
}

func populateFromArgsRecursive(val reflect.Value, cliParametersMap ArgMap, prefix string, explicit bool) {
	for i := 0; i < val.NumField(); i++ {
		valueField := val.Field(i)
		typeField := val.Type().Field(i)
		tag := typeField.Tag

		// load child
		if len(tag.Get(tagNested)) > 0 {
			nextPrefix := buildPrefix(prefix, tag.Get(tagCliPrefix))
			populateFromArgsRecursive(valueField, cliParametersMap, nextPrefix, explicit)
		}

		// If the current property does not have a CLI-mapping, ignore
		cliArgName := tag.Get(tagCliArgName)
		if len(cliArgName) <= 0 {
			continue
		}

		if len(prefix) > 0 {
			cliArgName = fmt.Sprintf("%s-%s", prefix, cliArgName)
		}

		attributeType := fmt.Sprintf("%s", typeField.Type)
		defaultVal := tag.Get(tagDefault)
		switch attributeType {
		case typeString:
			v, ok := cliParametersMap.getString(cliArgName)
			if ok && (explicit || v != defaultVal) {
				val.Field(i).SetString(v)
			}
		case typeStringSlice:
			v, ok := cliParametersMap.getStringSlice(cliArgName)
			if ok && (explicit || !reflect.DeepEqual(v, strings.Split(defaultVal, ","))) {
				rval := reflect.MakeSlice(typeField.Type, len(v), cap(v))
				for idx, item := range v {
					rval.Index(idx).SetString(item)
				}
				val.Field(i).Set(rval)
			}
		case typeInt, typeInt64:
			v, ok := cliParametersMap.getInt64(cliArgName)
			if ok && (explicit || v != defaultInt64FromString(defaultVal)) {
				val.Field(i).SetInt(v)
			}
		case typeBool:
			v, ok := cliParametersMap.getBool(cliArgName)
			if ok && (explicit || v != defaultBoolFromString(defaultVal)) {
				val.Field(i).SetBool(v)
			}
		}
	}
}

func cliParametersRecursive(val reflect.Value, prefix string, registry *flag.FlagSet) ArgMap {
	var toReturn = make(ArgMap)

	for i := 0; i < val.NumField(); i++ {
		valueField := val.Field(i)
		typeField := val.Type().Field(i)
		tag := typeField.Tag

		// If it's a nested structure, process the child members and then merge the results
		if len(tag.Get(tagNested)) > 0 {
			nextPrefix := buildPrefix(prefix, tag.Get(tagCliPrefix))
			children := cliParametersRecursive(valueField, nextPrefix, registry)
			for k, v := range children {
				toReturn[k] = v
			}
		}

		cliArgName := tag.Get(tagCliArgName)
		if len(cliArgName) <= 0 {
			continue
		}

		if len(prefix) > 0 {
			cliArgName = fmt.Sprintf("%s-%s", prefix, cliArgName)
		}

		def := tag.Get(tagDefault)
		desc := tag.Get(tagDescription)
		switch typeField.Type.String() {
		case typeString, typeStringSlice: // flags for string & []string are set as strings
			toReturn[cliArgName] = registry.String(cliArgName, def, desc)
		case typeInt, typeInt64:
			toReturn[cliArgName] = registry.Int64(cliArgName, defaultInt64FromString(def), desc)
		case typeBool:
			toReturn[cliArgName] = registry.Bool(cliArgName, defaultBoolFromString(def), desc)
		}
	}
	return toReturn
}

func buildPrefix(current string, nested string) string {
	if len(current) == 0 && len(nested) == 0 {
		return ""
	}

	if len(nested) == 0 {
		return current
	}

	if len(current) == 0 {
		return nested
	}

	return fmt.Sprintf("%s-%s", current, nested)
}

func defaultBoolFromString(str string) bool {
	res, _ := strconv.ParseBool(str)
	return res
}

func defaultInt64FromString(str string) int64 {
	res, _ := strconv.ParseInt(str, 10, 64)
	return res
}

func defaultStringSliceFromString(str string) []string {
	return strings.Split(str, ",")
}
