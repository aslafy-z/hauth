package common

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
)

// HoldsLogin reports whether a JSON file of a CLI says anything beside the keys
// given: signing out often leaves an empty object, and a crash a cut file.
func HoldsLogin(content []byte, beside ...string) bool {
	var m map[string]any
	if json.Unmarshal(content, &m) != nil {
		return false
	}
	for k, v := range m {
		if !slices.Contains(beside, k) && says(v) {
			return true
		}
	}
	return false
}

func says(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case map[string]any:
		for _, in := range v {
			if says(in) {
				return true
			}
		}
		return false
	case []any:
		return len(v) > 0
	}
	return true
}

// PlainJSON writes a value in one way, whatever the spaces and the order of the
// keys. It returns "" for what is no JSON.
func PlainJSON(data []byte) string {
	var v any
	if json.Unmarshal(data, &v) != nil {
		return ""
	}
	out, _ := json.Marshal(v)
	return string(out)
}

// EditJSON changes the keys of an object. It returns data itself when that
// changes nothing, or when data is no object.
func EditJSON(data []byte, change func(map[string]json.RawMessage)) []byte {
	var before map[string]json.RawMessage
	if json.Unmarshal(data, &before) != nil || before == nil {
		return data
	}
	after := maps.Clone(before)
	change(after)
	if maps.EqualFunc(before, after, sameJSON) {
		return data
	}
	out, err := json.MarshalIndent(after, "", "  ")
	if err != nil {
		return data
	}
	return append(out, '\n')
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// WriteFile replaces a file in one step that a power cut cannot leave half
// done.
func WriteFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hauth-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
