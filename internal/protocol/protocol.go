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

// Exit ends the plugin run.
func Exit() []byte { return []byte(`"Exit"`) }

// Choice asks the user to pick one of choices.
func Choice(name, query string, choices []string) []byte {
	b, _ := json.Marshal(map[string]any{"Choice": map[string]any{"name": name, "query": query, "choices": choices}})
	return b
}

// Text asks the user for free text.
func Text(name, query string) []byte {
	b, _ := json.Marshal(map[string]any{"Text": map[string]any{"name": name, "query": query}})
	return b
}

// HostMessage is the host's reply to a prompt.
type HostMessage struct {
	Kill  bool
	Name  string
	Value string
}

// ParseHostMessage decodes a HostMessage. pupdate sends Kill as the bare
// string "Kill", the pocket-plugin README documents {"Kill": {}}; both are accepted.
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
