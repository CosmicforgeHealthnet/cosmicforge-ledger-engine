// Package apispec serves the API's OpenAPI description, so the console can show the reference and
// make a Postman collection from the same document the tests keep honest.
package apispec

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var source []byte

// JSON is the description as JSON, made once. Servers are left out: each reader knows its own API address.
var JSON = sync.OnceValues(func() ([]byte, error) {
	var doc any
	if e := yaml.Unmarshal(source, &doc); e != nil {
		return nil, e
	}
	plain, e := jsonable(doc)
	if e != nil {
		return nil, e
	}
	if m, ok := plain.(map[string]any); ok {
		delete(m, "servers")
	}
	return json.Marshal(plain)
})

// jsonable turns what YAML gives into what JSON can hold: every key a string.
func jsonable(v any) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			var e error
			if x[k], e = jsonable(item); e != nil {
				return nil, e
			}
		}
		return x, nil
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			plain, e := jsonable(item)
			if e != nil {
				return nil, e
			}
			out[fmt.Sprint(k)] = plain
		}
		return out, nil
	case []any:
		for i, item := range x {
			var e error
			if x[i], e = jsonable(item); e != nil {
				return nil, e
			}
		}
		return x, nil
	}
	return v, nil
}
