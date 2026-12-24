package internal

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

type testItem struct {
	Name    string
	Pending []string `json:",omitempty"`
	Raw     json.RawMessage
}

type testDoc struct {
	Items map[string]testItem
	List  []testItem
}

func TestKeepUnknownJSON(t *testing.T) {
	prev := `{"Items":{"a":{"Name":"a","Pending":["x"],"Raw":{"z":1},"Future":2},"gone":{"Name":"g"}},"List":[{"Name":"l","Future":3}],"Later":true}`
	next, _ := json.Marshal(testDoc{Items: map[string]testItem{"a": {Name: "a2", Raw: json.RawMessage(`{"y":1}`)}}, List: []testItem{{Name: "l"}}})
	var got, want any
	json.Unmarshal(KeepUnknownJSON([]byte(prev), next, reflect.TypeFor[testDoc]()), &got)
	json.Unmarshal([]byte(`{"Items":{"a":{"Name":"a2","Raw":{"y":1},"Future":2}},"List":[{"Name":"l","Raw":null}],"Later":true}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if out := KeepUnknownJSON(nil, next, reflect.TypeFor[testDoc]()); string(out) != string(next) {
		t.Fatalf("no previous encoding: %s", out)
	}
}

func TestUnknownYAMLKeys(t *testing.T) {
	type link struct {
		Port int
		Node string `yaml:",omitempty"`
	}
	type meta struct {
		HostFiles []string `yaml:"host_files"`
		Links     map[string]link
		Any       any
	}
	var n yaml.Node
	if err := yaml.Unmarshal([]byte("host_files: [a]\nhostfiles: [b]\nlinks:\n  x: {port: 1, node: n, via: m}\nany: {free: form}\nnew: 1\n"), &n); err != nil {
		t.Fatal(err)
	}
	if got := UnknownYAMLKeys(&n, reflect.TypeFor[meta]()); !slices.Equal(got, []string{"hostfiles", "links.x.via", "new"}) {
		t.Fatal(got)
	}
}
