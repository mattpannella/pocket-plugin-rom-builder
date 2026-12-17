// Package protocol encodes the pocket-plugin messages exchanged with the host
// (pupdate, Pocket Sync). They are Rust enums serialized by serde's default
// externally tagged representation:
//
//	plugin → host: {"Choice":{"name","query","choices"}} | {"Text":{"name","query"}} | "Exit"
//	host → plugin: {"Answer":{"name","value"}} | "Kill" | {"Kill":{}} | {"Kill":null}
package protocol

import (
	"encoding/json"
	"fmt"
)

func Exit() []byte { return []byte(`"Exit"`) }

func Choice(name, query string, choices []string) []byte {
	msg := map[string]any{"Choice": map[string]any{"name": name, "query": query, "choices": choices}}
	b, _ := json.Marshal(msg)
	return b
}

type HostMessage struct {
	Kill  bool
	Name  string
	Value string
}

// ParseHostMessage accepts every Kill form: pupdate sends the bare string
// "Kill", while the pocket-plugin README documents {"Kill": {}}.
func ParseHostMessage(data []byte) (HostMessage, error) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return HostMessage{}, fmt.Errorf("invalid host message: %w", err)
	}
	switch v := raw.(type) {
	case string:
		if v == "Kill" {
			return HostMessage{Kill: true}, nil
		}
	case map[string]any:
		if len(v) == 1 {
			if _, ok := v["Kill"]; ok {
				return HostMessage{Kill: true}, nil
			}
			if a, ok := v["Answer"].(map[string]any); ok {
				name, ok1 := a["name"].(string)
				value, ok2 := a["value"].(string)
				if ok1 && ok2 {
					return HostMessage{Name: name, Value: value}, nil
				}
			}
		}
	}
	return HostMessage{}, fmt.Errorf("unknown host message: %s", data)
}
