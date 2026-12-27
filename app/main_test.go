package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const fakePods = `{"items":[
 {"metadata":{"name":"w-c","creationTimestamp":"2026-01-01T00:00:05Z"},"status":{"phase":"Running","podIP":"10.244.0.3"}},
 {"metadata":{"name":"w-b","creationTimestamp":"2026-01-01T00:00:00Z"},"status":{"phase":"Running"}},
 {"metadata":{"name":"w-a","creationTimestamp":"2026-01-01T00:00:00Z"},"status":{"phase":"Running"}},
 {"metadata":{"name":"w-dying","creationTimestamp":"2025-01-01T00:00:00Z","deletionTimestamp":"2026-01-01T00:00:00Z"},"status":{"phase":"Running"}},
 {"metadata":{"name":"w-failed","creationTimestamp":"2025-01-01T00:00:00Z"},"status":{"phase":"Failed"}}
]}`

func fakeServer(t *testing.T, status int) *server {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/demo/pods" || r.URL.Query().Get("labelSelector") != "app=w" {
			t.Errorf("잘못된 요청: %s", r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("토큰 누락")
		}
		w.WriteHeader(status)
		w.Write([]byte(fakePods))
	}))
	t.Cleanup(api.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &server{pod: "w-c", namespace: "demo", selector: "app=w", apiURL: api.URL, tokenFile: tok, client: api.Client()}
}

func TestIndex(t *testing.T) {
	in := fakeServer(t, 200).info(context.Background())
	if in.Error != "" || in.Index != 3 || in.Total != 3 {
		t.Fatalf("3/3을 기대했지만 %d/%d (%s)", in.Index, in.Total, in.Error)
	}
	if in.Pods[0].Name != "w-a" || in.Pods[1].Name != "w-b" {
		t.Fatalf("생성 시각이 같으면 이름순이어야 함: %+v", in.Pods)
	}
}

func TestForbiddenStillServes(t *testing.T) {
	rec := httptest.NewRecorder()
	fakeServer(t, 403).routes().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 200 {
		t.Fatalf("API가 막혀도 페이지는 떠야 함: %d", rec.Code)
	}
}
