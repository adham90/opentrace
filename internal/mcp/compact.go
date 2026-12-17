package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
)

const (
	// compactArrayCap caps arrays nested inside a response (backtraces,
	// per-group samples, alert lists) in compact mode. Top-level arrays are
	// the page the caller asked for with limit/offset and are never cut, or
	// pagination would silently skip results.
	compactArrayCap = 20
	// briefArrayCap caps top-level arrays in brief mode.
	briefArrayCap = 3
	// compactHoistMin is the smallest list whose identical fields are hoisted
	// into a shared "<key>_common" object.
	compactHoistMin = 3
	// suggestionsKey is the response key holding follow-up suggestions.
	suggestionsKey = "suggested_tools"
)

// compactRedundantKeys maps a top-level key to the sibling that makes it
// redundant: logs search renders every entry twice, once as JSON and once as
// a text_summary line.
var compactRedundantKeys = map[string]string{
	"text_summary": "entries",
}

// suggestionInternalFields are ranking internals that tell the agent nothing.
var suggestionInternalFields = []string{"ranking_source"}

// compactResponse shrinks a decoded tool response in place without dropping
// information an agent can act on:
//
//   - fields that are null, "", {} or [] are omitted (a top-level [] stays,
//     so "no results" remains explicit);
//   - inside list items, false and 0 are omitted too: they are per-row
//     defaults, while at the top level a 0 is often the answer;
//   - a field with the same value in every item of a list is written once,
//     in "<list>_common";
//   - nested lists are capped at compactArrayCap with "<list>_total";
//   - suggested_tools lose their ranking internals, and keys made redundant
//     by a sibling (compactRedundantKeys) are dropped.
func compactResponse(data map[string]any) {
	for key, sibling := range compactRedundantKeys {
		if _, ok := data[sibling]; ok {
			delete(data, key)
		}
	}
	if list, ok := data[suggestionsKey].([]any); ok {
		for _, s := range list {
			if m, ok := s.(map[string]any); ok {
				for _, f := range suggestionInternalFields {
					delete(m, f)
				}
			}
		}
	}
	compactObject(data, 0, false)
}

// compactObject applies the compact rules to m at the given depth. inItem is
// true when m is (inside) an element of a list.
func compactObject(m map[string]any, depth int, inItem bool) {
	for key, v := range m {
		switch val := v.(type) {
		case nil:
			delete(m, key)
		case string:
			if val == "" {
				delete(m, key)
			}
		case bool:
			if !val && inItem {
				delete(m, key)
			}
		case json.Number:
			if inItem && isZeroNumber(val) {
				delete(m, key)
			}
		case map[string]any:
			compactObject(val, depth+1, inItem)
			if len(val) == 0 {
				delete(m, key)
			}
		case []any:
			compactList(m, key, val, depth)
		}
	}
}

// compactList compacts the list stored under m[key].
func compactList(m map[string]any, key string, list []any, depth int) {
	if len(list) == 0 {
		if depth > 0 {
			delete(m, key)
		}
		return
	}
	for _, item := range list {
		if obj, ok := item.(map[string]any); ok {
			compactObject(obj, depth+1, true)
		}
	}
	if key != suggestionsKey {
		hoistCommonFields(m, key, list)
	}
	if depth > 0 && len(list) > compactArrayCap {
		m[key] = list[:compactArrayCap]
		setIfAbsent(m, key+"_total", len(list))
	}
}

// hoistCommonFields moves scalar fields that are identical across every item
// of list into m["<key>_common"]. A field whose value m itself already states
// (an environment the whole response is scoped to) is dropped from the items
// without being repeated.
func hoistCommonFields(m map[string]any, key string, list []any) {
	commonKey := key + "_common"
	if len(list) < compactHoistMin {
		return
	}
	if _, taken := m[commonKey]; taken {
		return
	}
	first, ok := list[0].(map[string]any)
	if !ok {
		return
	}
	common := map[string]any{}
	for field, v := range first {
		if !isScalar(v) {
			continue
		}
		same := true
		for _, item := range list[1:] {
			obj, ok := item.(map[string]any)
			if !ok || obj[field] != v {
				same = false
				break
			}
		}
		if same {
			common[field] = v
		}
	}
	if len(common) == 0 || len(common) == len(first) {
		return
	}
	for _, item := range list {
		obj := item.(map[string]any)
		for field := range common {
			delete(obj, field)
		}
	}
	for field, v := range common {
		if m[field] == v {
			delete(common, field)
		}
	}
	if len(common) > 0 {
		m[commonKey] = common
	}
}

// isScalar reports whether v is a JSON string, number or boolean.
func isScalar(v any) bool {
	switch v.(type) {
	case string, json.Number, bool:
		return true
	}
	return false
}

// isZeroNumber reports whether n is numerically zero.
func isZeroNumber(n json.Number) bool {
	f, err := n.Float64()
	return err == nil && f == 0
}

// setIfAbsent sets m[key] unless the response already uses that key.
func setIfAbsent(m map[string]any, key string, v any) {
	if _, ok := m[key]; !ok {
		m[key] = v
	}
}

// decodeObject decodes a JSON object, keeping numbers exact: log IDs are
// int64 and would lose precision as float64.
func decodeObject(text string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil {
		return nil, false
	}
	return data, true
}

// encodeObject marshals a response without escaping <, > and &, which tool
// output (SQL, URLs, log lines) is full of.
func encodeObject(data map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// shortDescription drops a trailing ": a, b, c" action list from a tool
// description when every listed item is one of the tool's actions — discover
// already lists the actions next to it.
func shortDescription(desc string, actions []string) string {
	prefix, list, ok := strings.Cut(desc, ": ")
	if !ok || len(actions) == 0 {
		return desc
	}
	known := make(map[string]bool, len(actions))
	for _, a := range actions {
		known[a] = true
	}
	for _, item := range strings.Split(list, ",") {
		if !known[strings.TrimSpace(item)] {
			return desc
		}
	}
	return prefix
}
