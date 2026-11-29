package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetContext_DecodesRecordsWithAndWithoutKey(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/settings":
			_, _ = w.Write([]byte(`{"context":{"default":"volatile","stores":["volatile"]}}`))
		case "/context/global":
			_, _ = w.Write([]byte(`{"volatile":{"a":{"format":"Object","msg":"{\"answer\":[42,true,null]}"},"b":{"format":"string[4]","msg":"true"},"c":{"format":"array[1]","msg":"[42]"},"d":{"format":"boolean","msg":"true"},"e":{"format":"number","msg":"42"},"f":{"format":"null","msg":"(undefined)"}}}`))
		case "/context/global/a":
			_, _ = w.Write([]byte(`{"format":"Object","msg":"{\"answer\":[42,true,null]}"}`))
		case "/context/global/missing":
			_, _ = w.Write([]byte(`{"format":"undefined","msg":"(undefined)"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer h.Close()
	s := newTestServerAt(t, h.URL, t.TempDir())
	for _, tc := range []struct{ key, want string }{
		{"a", `[{"key":"a","value":{"answer":[42,true,null]},"store":"volatile"}]`},
		{"", `[{"key":"a","value":{"answer":[42,true,null]},"store":"volatile"},{"key":"b","value":"true","store":"volatile"},{"key":"c","value":[42],"store":"volatile"},{"key":"d","value":true,"store":"volatile"},{"key":"e","value":42,"store":"volatile"},{"key":"f","value":null,"store":"volatile"}]`},
		{"missing", `[]`},
	} {
		res, err := callHelperTool(context.Background(), s, "get_context", map[string]any{"scope": "global", "key": tc.key})
		want := "```json\n" + prettyJSON([]byte(tc.want)) + "\n```"
		if err != nil || res.IsError || resultFirstText(res) != want {
			t.Errorf("key=%q got=%+v err=%v want=%s", tc.key, res, err, want)
		}
	}
}
