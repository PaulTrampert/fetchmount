package dropbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// webServer is an account whose root_info is info. items are get_metadata's
// answers by namespace (the Dropbox-API-Path-Root header's) and ID.
func webServer(t *testing.T, info string, items map[string]map[string]string) *Service {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2/users/get_current_account":
			w.Write([]byte(`{"root_info":` + info + `}`))
		case "/2/files/get_metadata":
			var root struct {
				NS string `json:"namespace_id"`
			}
			if h := r.Header.Get("Dropbox-API-Path-Root"); h != "" {
				if err := json.Unmarshal([]byte(h), &root); err != nil {
					t.Errorf("Dropbox-API-Path-Root %q: %v", h, err)
				}
			}
			var arg struct {
				Path string `json:"path"`
			}
			if err := json.NewDecoder(r.Body).Decode(&arg); err != nil {
				t.Error(err)
			}
			if md, ok := items[root.NS][arg.Path]; ok {
				w.Write([]byte(md))
				return
			}
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error_summary":"path/not_found/..","error":{".tag":"path","path":{".tag":"not_found"}}}`))
		default:
			t.Errorf("unexpected call to %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return &Service{client: srv.Client(), invalidate: func() {}, api: srv.URL + "/2"}
}

func checkWebURL(t *testing.T, s *Service, want map[string]string) {
	t.Helper()
	for id, w := range want { // w "": an error
		u, err := s.WebURL(context.Background(), id)
		if u != w || (err == nil) != (w != "") {
			t.Errorf("namespace %q: WebURL(%q) = %q, %v; want %q", s.ns, id, u, err, w)
		}
	}
}

func TestWebURL(t *testing.T) {
	s := webServer(t, `{".tag":"user","root_namespace_id":"1","home_namespace_id":"1"}`,
		map[string]map[string]string{"1": {
			"id:top":    `{".tag":"file","id":"id:top","name":"a.txt","path_display":"/a.txt"}`,
			"id:file":   `{".tag":"file","id":"id:file","name":"R&D + 100%? #1.txt","path_display":"/My Docs/50% é/R&D + 100%? #1.txt"}`,
			"id:folder": `{".tag":"folder","id":"id:folder","name":"What? #2","path_display":"/My Docs/What? #2"}`,
			// Not mounted in the account: no path.
			"id:unmounted": `{".tag":"file","id":"id:unmounted","name":"b.txt"}`,
		}})
	checkWebURL(t, s, map[string]string{
		"id:top":       "https://www.dropbox.com/home?preview=a.txt",
		"id:file":      "https://www.dropbox.com/home/My%20Docs/50%25%20%C3%A9?preview=R%26D%20%2B%20100%25%3F%20%231.txt",
		"id:folder":    "https://www.dropbox.com/home/My%20Docs/What%3F%20%232",
		TopID:          "https://www.dropbox.com/home",
		"id:unmounted": "",
		"id:gone":      "",
		"/a.txt":       "", // a path, not an ID
		"":             "",
	})
}

// In a team space, the web interface's paths start at the team's root,
// whether the profile reads the member's folder ("dropbox:"), the team's
// root ("dropbox:/") or another namespace (rclone's root_namespace).
func TestWebURLTeamSpace(t *testing.T) {
	s := webServer(t, `{".tag":"team","root_namespace_id":"7","home_namespace_id":"1","home_path":"/Sarah Doe"}`,
		map[string]map[string]string{
			"": {"id:own": `{".tag":"file","id":"id:own","name":"a.txt","path_display":"/Docs/a.txt"}`},
			"7": {
				"id:own":  `{".tag":"file","id":"id:own","name":"a.txt","path_display":"/Sarah Doe/Docs/a.txt"}`,
				"id:team": `{".tag":"folder","id":"id:team","name":"Plans","path_display":"/Marketing/Plans"}`,
			},
		})
	own := "https://www.dropbox.com/home/Sarah%20Doe/Docs?preview=a.txt"
	team := "https://www.dropbox.com/home/Marketing/Plans"
	member := "https://www.dropbox.com/home/Sarah%20Doe"
	for ns, top := range map[string]string{
		"":  member,
		"1": member,
		"7": "https://www.dropbox.com/home",
		"9": "",
	} {
		s.ns = ns
		checkWebURL(t, s, map[string]string{"id:own": own, "id:team": team, TopID: top})
	}
}
