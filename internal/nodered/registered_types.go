package nodered

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// defaultRegisteredTypesTTL bounds how long a palette snapshot is trusted.
// A module added or removed outside MCP (editor, CLI, npm) becomes visible
// after this window without restarting the server; the cache still keeps
// repeated writes inside the window from re-reading GET /nodes.
const defaultRegisteredTypesTTL = 30 * time.Second

type registeredTypeCache struct {
	mu        sync.Mutex
	types     map[string]bool
	fetchedAt time.Time
}

// registeredTypes returns the palette snapshot, refreshing it once the
// freshness window has elapsed. A refresh failure is returned to the caller,
// which refuses the write: a validation may never be decided on a snapshot
// known to be past its window.
func (c *Client) registeredTypes(ctx context.Context) (map[string]bool, error) {
	cache := &c.registeredTypesCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.types != nil && c.clockNow().Sub(cache.fetchedAt) < c.paletteTTL() {
		return cache.types, nil
	}
	modules, err := c.ListNodes(ctx)
	if err != nil {
		// Drop the expired snapshot so the next attempt retries the read
		// instead of serving data the window has already rejected.
		cache.types = nil
		cache.fetchedAt = time.Time{}
		return nil, fmt.Errorf("refreshing the node palette to validate this write: %w; nothing was deployed — run list_nodes to inspect the palette, then retry", err)
	}
	types := make(map[string]bool)
	for _, module := range modules {
		for _, typ := range module.Types {
			types[typ] = true
		}
	}
	cache.types = types
	cache.fetchedAt = c.clockNow()
	return types, nil
}

// paletteTTL is the configured freshness window, defaulting to
// defaultRegisteredTypesTTL when a Client was not built through NewClient.
func (c *Client) paletteTTL() time.Duration {
	if c.registeredTypesTTL > 0 {
		return c.registeredTypesTTL
	}
	return defaultRegisteredTypesTTL
}

// clockNow reads the clock used for the freshness window; it is injectable so
// tests advance time instead of sleeping.
func (c *Client) clockNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) invalidateRegisteredTypes() {
	c.registeredTypesCache.mu.Lock()
	c.registeredTypesCache.types = nil
	c.registeredTypesCache.mu.Unlock()
}

// validateRegisteredNodeTypes checks only the supplied candidate JSON. existing
// carries the current flow array when subflow IDs must be resolved.
func (c *Client) validateRegisteredNodeTypes(ctx context.Context, candidate json.RawMessage, existing []json.RawMessage) error {
	var types map[string]bool
	var subflows map[string][]any
	var value any
	if err := json.Unmarshal(candidate, &value); err != nil {
		return fmt.Errorf("checking candidate node types: %w", err)
	}
	var check func(any) error
	check = func(v any) error {
		switch v := v.(type) {
		case []any:
			for _, child := range v {
				if err := check(child); err != nil {
					return err
				}
			}
		case map[string]any:
			if typ, ok := v["type"].(string); ok {
				if strings.HasPrefix(typ, "subflow:") {
					if subflows == nil {
						values := []any{value}
						for _, raw := range existing {
							var entry any
							if json.Unmarshal(raw, &entry) == nil {
								values = append(values, entry)
							}
						}
						subflows = indexSubflowDefinitions(values)
					}
					id := strings.TrimPrefix(typ, "subflow:")
					if _, ok := subflows[id]; !ok {
						return fmt.Errorf("node type %q references subflow %q, but this configuration carries no definition for it", typ, id)
					}
				} else if typ != "tab" && typ != "group" && typ != "junction" && typ != "subflow" {
					if types == nil {
						var err error
						types, err = c.registeredTypes(ctx)
						if err != nil {
							return err
						}
					}
					if !types[typ] {
						return unregisteredTypeError(typ)
					}
				}
			}
			for _, key := range []string{"nodes", "configs", "subflows"} {
				if err := check(v[key]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return check(value)
}

func unregisteredTypeError(typ string) error {
	return fmt.Errorf("node type %q is not registered; use search_nodes to find it or install_node to install it", typ)
}
