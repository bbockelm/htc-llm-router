package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func TestRequireAdminKey(t *testing.T) {
	h := RequireAdminKey([]string{"open-sesame", "second-key"}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	for _, x := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"no credentials", nil, 401},
		{"bearer", map[string]string{"Authorization": "Bearer open-sesame"}, 200},
		{"bearer, second key", map[string]string{"Authorization": "Bearer second-key"}, 200},
		{"bearer, scheme in lower case", map[string]string{"Authorization": "bearer open-sesame"}, 200},
		{"wrong bearer", map[string]string{"Authorization": "Bearer open-sesam"}, 401},
		{"empty bearer", map[string]string{"Authorization": "Bearer "}, 401},
		{"key alone", map[string]string{"Authorization": "open-sesame"}, 401},
		{"X-Api-Key", map[string]string{"X-Api-Key": "open-sesame"}, 401},
		{"basic", map[string]string{"Authorization": basic("staff", "open-sesame")}, 200},
		{"basic, any user", map[string]string{"Authorization": basic("someone-else@example.org", "second-key")}, 200},
		{"basic, empty user", map[string]string{"Authorization": basic("", "open-sesame")}, 200},
		{"basic, user with colons", map[string]string{"Authorization": basic("http://idp.example.org/users/123", "open-sesame")}, 200},
		{"basic, key as the user", map[string]string{"Authorization": basic("open-sesame", "x")}, 401},
		{"basic, wrong password", map[string]string{"Authorization": basic("staff", "wrong")}, 401},
		{"basic, empty password", map[string]string{"Authorization": basic("staff", "")}, 401},
		{"basic, no colon", map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("open-sesame"))}, 401},
		{"basic, not base64", map[string]string{"Authorization": "Basic open-sesame"}, 401},
		{"basic, nothing", map[string]string{"Authorization": "Basic "}, 401},
		// The headers that name the admin record who acted; they let no one in.
		{"proxy user headers", map[string]string{"X-Forwarded-User": "staff", "X-Forwarded-Email": "staff@example.org",
			"X-Auth-Request-User": "staff", "X-Auth-Request-Email": "staff@example.org"}, 401},
	} {
		req := httptest.NewRequest(http.MethodGet, "/admin/tokens", nil)
		for k, v := range x.headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != x.want {
			t.Errorf("%s: %d %s", x.name, w.Code, w.Body)
			continue
		}
		if x.want != 401 {
			continue
		}
		var body map[string]string
		if w.Header().Get("WWW-Authenticate") != "Bearer" || w.Header().Get("Content-Type") != "application/json" ||
			json.Unmarshal(w.Body.Bytes(), &body) != nil || body["error"] == "" || strings.Contains(w.Body.String(), "sesame") {
			t.Errorf("%s: %v %s", x.name, w.Header(), w.Body)
		}
	}
}

func TestLoadAdminKeys(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	keys, err := LoadAdminKeys(write("good", "# staff proxy\none\n\n  two  \n"))
	if err != nil || len(keys) != 2 || keys[0] != "one" || keys[1] != "two" {
		t.Errorf("%q %v", keys, err)
	}
	for name, text := range map[string]string{"empty": "", "comments": "# nothing\n\n", "colon": "one\nhas:colon\n"} {
		if _, err := LoadAdminKeys(write(name, text)); err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), "has:colon") {
			t.Errorf("%s: the error shows the key: %v", name, err)
		}
	}
	if _, err := LoadAdminKeys(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing file: no error")
	}
}
