package result

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// A kind of change that is only in the struct would be missing from every total.
func TestCountsHaveEveryKind(t *testing.T) {
	var counts Counts
	fields := reflect.ValueOf(&counts).Elem()
	for i := range fields.NumField() {
		fields.Field(i).SetInt(int64(i + 1))
	}
	each := counts.Each()
	if len(each) != fields.NumField() {
		t.Fatalf("got %v", each)
	}
	byName := make(map[string]int)
	for _, change := range each {
		byName[change.Name] = change.Count
	}
	double := reflect.ValueOf(counts.Plus(counts))
	for i := range fields.NumField() {
		if name := fields.Type().Field(i).Tag.Get("json"); byName[name] != i+1 {
			t.Errorf("%s: got %d", name, byName[name])
		}
		if got := double.Field(i).Int(); got != int64(2*(i+1)) {
			t.Errorf("twice %d is %d", i+1, got)
		}
	}

	data, err := json.Marshal(counts)
	if err != nil {
		t.Fatal(err)
	}
	var read Counts
	if err := json.Unmarshal(data, &read); err != nil || read != counts {
		t.Errorf("got %+v, %v", read, err)
	}
	for name, damaged := range map[string]string{
		"missing":  strings.Replace(string(data), `"create":1,`, "", 1),
		"null":     strings.Replace(string(data), `"create":1`, `"create":null`, 1),
		"negative": strings.Replace(string(data), `"create":1`, `"create":-1`, 1),
		"unknown":  strings.Replace(string(data), `"create":1`, `"create":1,"defer":0`, 1),
		"empty":    "{}",
	} {
		if err := json.Unmarshal([]byte(damaged), &read); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
