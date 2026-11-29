package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

type contextRecord struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
	Store string          `json:"store"`
}

type encodedContextValue struct {
	Message json.RawMessage `json:"msg"`
	Format  string          `json:"format"`
	Store   string          `json:"store"`
}

func (v encodedContextValue) value() json.RawMessage {
	if v.Format == "null" {
		return json.RawMessage("null")
	}
	if v.Format == "undefined" || v.Message == nil {
		return nil
	}
	// Node-RED's editor encoding stringifies JSON values. A string value
	// that happens to contain JSON must stay a string.
	if !strings.HasPrefix(v.Format, "string") {
		var decoded string
		if json.Unmarshal(v.Message, &decoded) == nil && json.Valid([]byte(decoded)) {
			return json.RawMessage(decoded)
		}
	}
	return v.Message
}

func (s *Server) contextRecords(ctx context.Context, raw json.RawMessage, key string) ([]contextRecord, error) {
	records := []contextRecord{}
	if key != "" {
		var encoded encodedContextValue
		if err := json.Unmarshal(raw, &encoded); err != nil {
			return nil, err
		}
		if value := encoded.value(); value != nil {
			store := encoded.Store
			if store == "" {
				store = s.defaultContextStore(ctx)
			}
			records = append(records, contextRecord{key, value, store})
		}
		return records, nil
	}
	var stores map[string]map[string]encodedContextValue
	if err := json.Unmarshal(raw, &stores); err != nil {
		return nil, err
	}
	for _, store := range slices.Sorted(maps.Keys(stores)) {
		for _, key := range slices.Sorted(maps.Keys(stores[store])) {
			if value := stores[store][key].value(); value != nil {
				records = append(records, contextRecord{key, value, store})
			}
		}
	}
	return records, nil
}

func (s *Server) defaultContextStore(ctx context.Context) string {
	// Keyed reads omit the default store's name. Don't guess a concrete
	// name when settings are unavailable (e.g. an editor-disabled runtime).
	var settings struct {
		Context struct {
			Default string `json:"default"`
		} `json:"context"`
	}
	raw, err := s.nrClient.GetSettings(ctx)
	if err == nil && json.Unmarshal(raw, &settings) == nil && settings.Context.Default != "" {
		return settings.Context.Default
	}
	return "default"
}
