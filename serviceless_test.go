package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// Saving the Settings form must not drop the policies chosen on the review page.
func TestServicelessChoiceSurvivesSettingsSave(t *testing.T) {
	a := &app{store: NewStore(filepath.Join(t.TempDir(), "s.json")), env: map[string]string{}}
	h := a.routes()
	send := func(method, path, body string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = "127.0.0.1"
		r.Header.Set("X-Requested-With", "pd-readiness")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := send(http.MethodPut, "/api/serviceless", `{"ids":["P1","P2"," P1 "]}`); code != 200 {
		t.Fatal(code)
	}
	form := defaultSettings()
	form.IncludedEPs = nil
	b, _ := json.Marshal(form)
	body := strings.Replace(string(b), `"included_eps":null,`, "", 1)
	if code := send(http.MethodPut, "/api/settings", body); code != 200 {
		t.Fatal(code)
	}
	if got := a.store.Get().IncludedEPs; len(got) != 2 || got[0] != "P1" || got[1] != "P2" {
		t.Fatal(got)
	}
	if code := send(http.MethodPut, "/api/serviceless", `{"ids":[]}`); code != 200 || len(a.store.Get().IncludedEPs) != 0 {
		t.Fatal("could not clear the choice")
	}
}
