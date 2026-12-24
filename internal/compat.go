package internal

import (
	"cmp"
	"encoding"
	"encoding/json"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	rawMessageType = reflect.TypeFor[json.RawMessage]()
	yamlNodeType   = reflect.TypeFor[yaml.Node]()
	// Values with their own decoding are treated as opaque.
	jsonOpaque = []reflect.Type{reflect.TypeFor[json.Unmarshaler](), reflect.TypeFor[encoding.TextUnmarshaler]()}
	yamlOpaque = []reflect.Type{reflect.TypeFor[yaml.Unmarshaler]()}
)

func indirect(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func implementsAny(t reflect.Type, ifaces []reflect.Type) bool {
	for _, i := range ifaces {
		if t.Implements(i) || reflect.PointerTo(t).Implements(i) {
			return true
		}
	}
	return false
}

func jsonField(t reflect.Type, key string) (reflect.StructField, bool) {
	for f := range t.Fields() {
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == "-" {
			continue
		}
		if f.Anonymous && tag == "" && indirect(f.Type).Kind() == reflect.Struct {
			if sf, ok := jsonField(indirect(f.Type), key); ok {
				return sf, true
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		if strings.EqualFold(cmp.Or(tag, f.Name), key) {
			return f, true
		}
	}
	return reflect.StructField{}, false
}

// KeepUnknownJSON adds the object members of prev that t does not declare to next,
// so a write-back by an older build keeps them. Members inside arrays are not kept.
func KeepUnknownJSON(prev, next []byte, t reflect.Type) []byte {
	out, _ := keepUnknown(prev, next, t)
	return out
}

func keepUnknown(prev, next json.RawMessage, t reflect.Type) (json.RawMessage, bool) {
	t = indirect(t)
	if t == rawMessageType || implementsAny(t, jsonOpaque) {
		return next, false
	}
	switch t.Kind() {
	case reflect.Struct:
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return next, false
		}
	default:
		return next, false
	}
	var p, n map[string]json.RawMessage
	if json.Unmarshal(prev, &p) != nil || json.Unmarshal(next, &n) != nil || p == nil || n == nil {
		return next, false
	}
	changed := false
	for k, pv := range p {
		nv, inNext := n[k]
		elem := t
		if t.Kind() == reflect.Struct {
			f, known := jsonField(t, k)
			if !known {
				if !inNext {
					n[k], changed = pv, true
				}
				continue
			}
			elem = f.Type
		} else {
			elem = t.Elem()
		}
		if !inNext {
			continue
		}
		if v, ok := keepUnknown(pv, nv, elem); ok {
			n[k], changed = v, true
		}
	}
	if !changed {
		return next, false
	}
	out, err := json.Marshal(n)
	if err != nil {
		return next, false
	}
	return out, true
}

func yamlField(t reflect.Type, key string) (reflect.StructField, bool) {
	for f := range t.Fields() {
		tag, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if tag == "-" || !f.IsExported() {
			continue
		}
		if strings.Contains(","+opts+",", ",inline,") {
			if sf, ok := yamlField(indirect(f.Type), key); ok {
				return sf, true
			}
			continue
		}
		if cmp.Or(tag, strings.ToLower(f.Name)) == key {
			return f, true
		}
	}
	return reflect.StructField{}, false
}

// UnknownYAMLKeys lists the mapping keys under n, as dotted paths, that a
// value of type t has no field for.
func UnknownYAMLKeys(n *yaml.Node, t reflect.Type) []string {
	var out []string
	unknownYAML(n, t, "", &out)
	return out
}

func unknownYAML(n *yaml.Node, t reflect.Type, prefix string, out *[]string) {
	if n == nil {
		return
	}
	if n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
		n = n.Content[0]
	}
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	t = indirect(t)
	if t == yamlNodeType || t.Kind() == reflect.Interface || implementsAny(t, yamlOpaque) {
		return
	}
	switch {
	case t.Kind() == reflect.Struct && n.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i].Value
			if k == "<<" {
				continue
			}
			f, ok := yamlField(t, k)
			if !ok {
				*out = append(*out, prefix+k)
				continue
			}
			unknownYAML(n.Content[i+1], f.Type, prefix+k+".", out)
		}
	case t.Kind() == reflect.Map && n.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			unknownYAML(n.Content[i+1], t.Elem(), prefix+n.Content[i].Value+".", out)
		}
	case (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) && n.Kind == yaml.SequenceNode:
		for _, c := range n.Content {
			unknownYAML(c, t.Elem(), prefix, out)
		}
	}
}
