package emby_test

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"fnos-emby-bridge/internal/emby"
	"fnos-emby-bridge/internal/fn"
	"fnos-emby-bridge/internal/mock"
)

func TestDownloadVideo(t *testing.T) {
	bridge, token := newV11Bridge(t)
	// Some flybook list/detail payloads omit can_play even though a stream file exists.
	mock.SetItemField("fv_001", "can_play", 0)
	t.Cleanup(func() { mock.SetItemField("fv_001", "can_play", 1) })
	for id, want := range map[string]bool{"fv_001": true, "lib_001": false} {
		var item struct{ CanDownload bool }
		if err := json.Unmarshal(getWithToken(t, bridge.URL+"/Items/"+id, token), &item); err != nil || item.CanDownload != want {
			t.Fatalf("%s CanDownload=%v, want %v (%v)", id, item.CanDownload, want, err)
		}
	}
	for _, tc := range []struct {
		name, method, endpoint, token, rng string
		status, n                          int
		rangeHeader                        string
	}{
		{"unauthenticated", "GET", "fv_001/Download", "", "", 401, -1, ""},
		{"full download", "GET", "fv_001/download", token, "", 200, 4096, ""},
		{"Yamby query token", "GET", "fv_001/Download?mediaSourceId=md_fv_001", token, "bytes=0-9", 206, 10, "bytes 0-9/4096"},
		{"invalid query token", "GET", "fv_001/Download?X-Emby-Token=invalid", "", "", 401, -1, ""},
		{"resume", "GET", "fv_001/Download", token, "bytes=100-199", 206, 100, "bytes 100-199/4096"},
		{"version", "GET", "fv_001/Download?MediaSourceId=md_fv_001", token, "", 200, 4096, ""},
		{"head", "HEAD", "fv_001/Download", token, "", 200, 0, ""},
		{"range head", "HEAD", "fv_001/Download", token, "bytes=10-19", 206, 0, "bytes 10-19/4096"},
		{"range head out of bounds", "HEAD", "fv_001/Download", token, "bytes=5000-", 416, 0, "bytes */4096"},
		{"foreign version", "GET", "fv_001/Download?MediaSourceId=md_other", token, "", 404, -1, ""},
		{"missing item", "GET", "missing/Download", token, "", 404, -1, ""},
		{"folder", "GET", "lib_001/Download", token, "", 404, -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, bridge.URL+"/emby/items/"+tc.endpoint, nil)
			if tc.name == "full download" || tc.name == "Yamby query token" {
				q := req.URL.Query()
				key := "api_key"
				if tc.name == "Yamby query token" {
					key = "X-Emby-Token"
				}
				q.Set(key, tc.token)
				req.URL.RawQuery = q.Encode()
			} else if tc.token != "" {
				req.Header.Set("X-Emby-Token", tc.token)
			}
			req.Header.Set("Range", tc.rng)
			resp, err := bridge.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.status || tc.n >= 0 && len(data) != tc.n || resp.Header.Get("Content-Range") != tc.rangeHeader {
				t.Fatalf("status=%d bytes=%d range=%q err=%v", resp.StatusCode, len(data), resp.Header.Get("Content-Range"), err)
			}
			if tc.status >= 400 {
				if resp.Header.Get("Content-Disposition") != "" {
					t.Fatal("error must not be returned as an attachment")
				}
				return
			}
			kind, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
			if err != nil || kind != "attachment" || params["filename"] != "a.mp4" {
				t.Fatalf("unexpected attachment header: %q", resp.Header.Get("Content-Disposition"))
			}
			if tc.method == "HEAD" {
				want := "4096"
				if tc.rng != "" {
					want = "10"
				}
				if resp.Header.Get("Content-Length") != want || mock.MockLastRangeHeader() != "bytes=0-0" {
					t.Fatalf("HEAD did not probe only one byte: %v", resp.Header)
				}
			}
			if tc.name == "resume" && data[0] != 100 {
				t.Fatalf("download starts with %d, want original byte 100", data[0])
			}
		})
	}
	logs := string(getWithToken(t, bridge.URL+"/debug/requests", token))
	if strings.Contains(logs, token) || !strings.Contains(logs, "X-Emby-Token=***") {
		t.Fatal("download query token was not redacted")
	}
}

func TestDownloadUsesUserSessionAndRejectsNonVideo(t *testing.T) {
	t.Chdir(t.TempDir())
	upstream := mock.NewHandler(false, "")
	for _, tc := range []struct {
		name, contentType, stream string
		want                      int
		filename                  string
	}{
		{"unicode", "video/mp4", "", 200, "测试影片.mp4"},
		{"HTML fallback", "text/html", "", 502, ""},
		{"malformed upstream response", "application/json", "", 502, ""},
		{"cloud only", "video/mp4", `,"cloud_storage_info":{"cloud_storage_type":4}`, 404, ""},
		{"STRM pointer", "video/mp4", "", 404, ""},
		{"external source", "video/mp4", `,"direct_link_qualities":[{"url":"https://invalid.example/video"}]`, 404, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v/api/v1/stream":
					name := "/private/测试影片.mp4"
					if tc.name == "STRM pointer" {
						name = "link.strm"
					}
					encodedName, _ := json.Marshal(name)
					io.WriteString(w, `{"code":0,"data":{"file_stream":{"file_name":`+string(encodedName)+`}`+tc.stream+`}}`)
				case "/v/api/v1/media/range/md_fv_001":
					if !strings.HasPrefix(r.Header.Get("Authorization"), "MOCKTOKEN_u_") {
						http.Error(w, "wrong session", 403)
						return
					}
					w.Header().Set("Content-Type", tc.contentType)
					w.Header().Set("Content-Length", strconv.Itoa(5))
					io.WriteString(w, "video")
				default:
					upstream.ServeHTTP(w, r)
				}
			}))
			defer srv.Close()
			client := fn.NewClient(srv.URL)
			client.SetToken("ADMIN_TOKEN")
			bridge := httptest.NewServer(emby.NewHandler(client, "test", "127.0.0.1:8096").Handler())
			defer bridge.Close()
			token := loginToken(t, bridge.URL, "u", "p")
			resp, err := bridge.Client().Get(bridge.URL + "/Items/fv_001/Download?api_key=" + token)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status=%d want=%d", resp.StatusCode, tc.want)
			}
			if tc.filename != "" {
				header := resp.Header.Get("Content-Disposition")
				_, params, err := mime.ParseMediaType(header)
				if err != nil || params["filename"] != tc.filename || !strings.Contains(header, "filename*=") {
					t.Fatalf("unexpected filename: %q", header)
				}
			}
		})
	}
}
