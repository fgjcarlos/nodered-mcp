package nodered

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// subflowWriters are the two tools that install a definition; both send it
// through PUT /flow/global, where the runtime does not assign "z".
var subflowWriters = map[string]func(*Client, json.RawMessage) error{
	"create": func(c *Client, def json.RawMessage) error {
		_, err := c.CreateSubflow(context.Background(), def)
		return err
	},
	"update": func(c *Client, def json.RawMessage) error {
		return c.UpdateSubflow(context.Background(), "sf_a", def, false)
	},
}

// subflowWriteServer serves the runtime state each writer expects and
// records the requests and the PUT body.
func subflowWriteServer(t *testing.T, writer string) (c *Client, put *[]byte, requests *int) {
	t.Helper()
	put, requests = new([]byte), new(int)
	global := emptyGlobalSubflowsBody
	if writer == "update" {
		global = globalSubflowsBody
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		switch {
		case r.URL.Path == "/flow/global" && r.Method == "GET":
			_, _ = w.Write([]byte(global))
		case r.URL.Path == "/flow/global" && r.Method == "PUT":
			*put, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return clientWithBackup(t, srv.URL), put, requests
}

// Issue #504: a member without "z" was stored without an owner, so the
// subflow threw when it started and its backups could not be restored.
func TestSubflowWrite_OwnsMembersWithoutZ(t *testing.T) {
	const def = `{"id":"sf_a","type":"subflow","name":"A","big":12345678901234567890,
		"in":[{"x":1,"y":1,"wires":[{"id":"n1"}]}],
		"out":[{"x":9,"y":1,"wires":[{"id":"n1","port":0}]}],
		"nodes":[
			{"id":"n1","type":"function","func":"return msg;","outputs":1,"x":5,"y":1,"wires":[["n2"]]},
			{"id":"n2","type":"debug","z":"","x":6,"y":1,"wires":[]},
			{"id":"n3","type":"debug","z":null,"x":7,"y":1,"wires":[]},
			{"id":"n4","type":"debug","z":"sf_a","x":8,"y":1,"wires":[]}],
		"configs":[{"id":"cfg","type":"mqtt-broker"}]}`

	for name, write := range subflowWriters {
		t.Run(name, func(t *testing.T) {
			c, put, _ := subflowWriteServer(t, name)
			if err := write(c, json.RawMessage(def)); err != nil {
				t.Fatalf("write: %v", err)
			}
			var sent struct {
				Subflows []map[string]json.RawMessage `json:"subflows"`
			}
			if err := json.Unmarshal(*put, &sent); err != nil || len(sent.Subflows) != 1 {
				t.Fatalf("want one subflow in the PUT body, got %s (err %v)", *put, err)
			}
			stored := sent.Subflows[0]
			if got := string(stored["big"]); got != "12345678901234567890" {
				t.Errorf("an unrelated field changed: %s", got)
			}

			// Flatten the way the runtime does, then judge the result with the
			// rules restore_backup applies.
			var flat []json.RawMessage
			members := 0
			for _, key := range []string{"nodes", "configs"} {
				var list []json.RawMessage
				if err := json.Unmarshal(stored[key], &list); err != nil {
					t.Fatalf("%s: %v", key, err)
				}
				for _, raw := range list {
					var m map[string]json.RawMessage
					_ = json.Unmarshal(raw, &m)
					if got := string(m["z"]); got != `"sf_a"` {
						t.Errorf("member %s has z=%s, want the subflow id", m["id"], got)
					}
					members++
				}
				flat = append(flat, list...)
				delete(stored, key)
			}
			if members != 5 {
				t.Errorf("sent %d members, want 5", members)
			}
			head, _ := json.Marshal(stored)
			doc, _ := json.Marshal(append(flat, head))
			if issues := ValidateEffectiveConfig(doc); len(issues) != 0 {
				t.Errorf("the stored configuration could not be restored: %+v", issues)
			}
		})
	}
}

// A "z" that names anything but the subflow files the member elsewhere, and
// that includes another member of the same definition.
func TestSubflowWrite_RefusesForeignZ(t *testing.T) {
	for _, z := range []string{`"tab_x"`, `"n2"`, `5`} {
		def := json.RawMessage(`{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[],"nodes":[
			{"id":"n1","type":"debug","z":` + z + `,"x":1,"y":1,"wires":[]},
			{"id":"n2","type":"debug","z":"sf_a","x":2,"y":1,"wires":[]}]}`)
		for name, write := range subflowWriters {
			t.Run(name+" z="+z, func(t *testing.T) {
				c, _, requests := subflowWriteServer(t, name)
				err := write(c, def)
				if err == nil || !strings.Contains(err.Error(), "n1") || !strings.Contains(err.Error(), "sf_a") {
					t.Fatalf("want a refusal naming the node and the subflow, got %v", err)
				}
				if *requests != 0 {
					t.Errorf("the runtime was contacted %d time(s) before the refusal", *requests)
				}
			})
		}
	}
}
