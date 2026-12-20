package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"nodebridge/internal/store"
)

func TestNodeComments(t *testing.T) {
	base := portPool(t, 1)
	f := newFixture(t, base, base)
	update := func(fn func(*store.State)) {
		t.Helper()
		if err := f.hub.Store.Update(func(s *store.State) error { fn(s); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	update(func(s *store.State) {
		for _, id := range []string{"a", "b"} {
			s.Nodes[id] = store.Node{ID: id, Name: id}
		}
		for _, name := range []string{"alice", "bob"} {
			s.Users[name] = store.User{Username: name, Created: time.Now().UTC()}
			s.Sessions[hashToken(name)] = store.Session{Username: name, Expires: time.Now().Add(time.Hour)}
		}
	})
	alice := &http.Cookie{Name: "nodebridge_session", Value: "alice"}
	bob := &http.Cookie{Name: "nodebridge_session", Value: "bob"}
	request := func(method, path string, body any, cookie *http.Cookie, want int) string {
		t.Helper()
		r := f.request(t, method, path, body, cookie)
		data := readBody(r)
		if r.StatusCode != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, r.StatusCode, want, data)
		}
		return strings.TrimSpace(data)
	}
	const a = "/api/nodes/a/comments"
	const b = "/api/nodes/b/comments"
	payload := map[string]string{"content": "  hello\n<script>  "}
	request("GET", a, nil, nil, 401)
	request("POST", a, payload, nil, 401)
	request("GET", "/api/nodes/missing/comments", nil, alice, 404)
	request("POST", "/api/nodes/missing/comments", payload, alice, 404)
	for _, invalid := range []map[string]string{{"content": " \n "}, {"content": strings.Repeat("字", 501)}, {"content": "x", "author": "admin"}} {
		request("POST", a, invalid, alice, 400)
	}
	var first commentView
	if err := json.Unmarshal([]byte(request("POST", a, payload, alice, 201)), &first); err != nil || first.Author != "alice" || first.Content != "hello\n<script>" || !first.CanDelete || first.ID == "" {
		t.Fatalf("%+v %v", first, err)
	}
	request("POST", a, map[string]string{"content": strings.Repeat("字", 500)}, bob, 201)
	request("PATCH", "/api/nodes/a", map[string]string{"name": "renamed"}, f.cookie, 200)
	var items []commentView
	if err := json.Unmarshal([]byte(request("GET", a, nil, bob, 200)), &items); err != nil || len(items) != 2 || !items[0].CanDelete || items[1].CanDelete || items[1].ID != first.ID {
		t.Fatalf("%+v %v", items, err)
	}
	if got := request("GET", b, nil, bob, 200); got != "[]" {
		t.Fatal(got)
	}
	request("DELETE", b+"/"+first.ID, nil, f.cookie, 404)
	request("DELETE", a+"/"+first.ID, nil, nil, 401)
	request("DELETE", a+"/"+first.ID, nil, bob, 403)
	request("DELETE", a+"/"+items[0].ID, nil, bob, 200)
	update(func(s *store.State) {
		s.Users["alice"] = store.User{Username: "alice", Created: time.Now().Add(time.Hour)}
	})
	request("DELETE", a+"/"+first.ID, nil, alice, 403)
	request("DELETE", a+"/"+first.ID, nil, f.cookie, 200)
	request("DELETE", a+"/"+first.ID, nil, f.cookie, 404)
	update(func(s *store.State) { s.Comments["a"] = make([]store.Comment, maxNodeComments) })
	request("POST", a, payload, bob, 409)
	request("POST", b, payload, bob, 201)
	request("DELETE", "/api/nodes/a", nil, f.cookie, 200)
	update(func(s *store.State) {
		if len(s.Comments["a"]) != 0 || len(s.Comments["b"]) != 1 {
			t.Error("unexpected comments after node removal")
		}
	})
}
