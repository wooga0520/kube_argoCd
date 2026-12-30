// whoami-pod: 요청을 받은 Pod가 Deployment의 몇 번째 Pod인지 보여주는 작은 WAS.
//
// Deployment의 Pod에는 순번이 없다. 그래서 쿠버네티스 API로 같은 라벨의 Pod를 조회해
// 생성 시각(같으면 이름) 순으로 정렬하고, 그 안에서 내 위치를 순번으로 쓴다.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

//go:embed index.html
var indexHTML string

var page = template.Must(template.New("index").Parse(indexHTML))

type Pod struct {
	Index   int       `json:"index"`
	Name    string    `json:"name"`
	IP      string    `json:"ip"`
	Phase   string    `json:"phase"`
	Created time.Time `json:"created"`
	Me      bool      `json:"me"`
}

type Info struct {
	Index   int    `json:"index"` // 1부터 시작. 0이면 알 수 없음
	Total   int    `json:"total"`
	Pod     string `json:"pod"`
	IP      string `json:"ip"`
	Node    string `json:"node"`
	Version string `json:"version"`
	Pods    []Pod  `json:"pods"`
	Error   string `json:"error,omitempty"`
}

// podList는 API 응답에서 필요한 필드만 담는다.
type podList struct {
	Items []struct {
		Metadata struct {
			Name              string     `json:"name"`
			CreationTimestamp time.Time  `json:"creationTimestamp"`
			DeletionTimestamp *time.Time `json:"deletionTimestamp"`
		} `json:"metadata"`
		Status struct {
			Phase string `json:"phase"`
			PodIP string `json:"podIP"`
		} `json:"status"`
	} `json:"items"`
}

type server struct {
	pod, ip, node, namespace, selector, version string

	apiURL    string
	tokenFile string
	client    *http.Client

	loadURL string        // 부하 테스트 요청을 보낼 주소
	bursts  chan struct{} // 동시에 처리하는 burst 수 제한

	mu       sync.Mutex // 아래 캐시 보호
	cached   []Pod
	cacheErr error
	cachedAt time.Time
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func newServer() (*server, error) {
	hostname, _ := os.Hostname()
	s := &server{
		pod:       env("POD_NAME", hostname),
		ip:        os.Getenv("POD_IP"),
		node:      os.Getenv("NODE_NAME"),
		namespace: env("POD_NAMESPACE", "default"),
		selector:  env("POD_SELECTOR", "app=whoami-pod"),
		version:   env("APP_VERSION", "dev"),
		tokenFile: saDir + "/token",
		loadURL:   env("LOAD_TARGET", "http://whoami-pod") + "/api/hit",
		bursts:    make(chan struct{}, maxBursts),
	}
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	if host == "" {
		return s, nil // 클러스터 밖에서 실행 중
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("ServiceAccount CA 읽기 실패: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("ServiceAccount CA 파싱 실패")
	}
	s.apiURL = "https://" + net.JoinHostPort(host, env("KUBERNETES_SERVICE_PORT", "443"))
	s.client = &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}
	return s, nil
}

func (s *server) listPods(ctx context.Context) ([]Pod, error) {
	if s.apiURL == "" {
		return nil, errors.New("쿠버네티스 밖에서 실행 중이라 순번을 알 수 없습니다")
	}
	// 토큰은 주기적으로 교체되므로 매번 다시 읽는다.
	token, err := os.ReadFile(s.tokenFile)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/api/v1/namespaces/%s/pods?labelSelector=%s",
		s.apiURL, url.PathEscape(s.namespace), url.QueryEscape(s.selector))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("쿠버네티스 API 응답 %s (403이면 RBAC 확인)", res.Status)
	}
	var list podList
	if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
		return nil, err
	}
	return rank(list, s.pod), nil
}

// pods는 Pod 목록을 1초 동안 재사용한다. 부하를 줄 때 쿠버네티스 API 서버까지 같은 양의 요청을 받지 않게 한다.
func (s *server) pods() ([]Pod, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedAt.IsZero() || time.Since(s.cachedAt) > time.Second {
		// 결과를 여러 요청이 나눠 쓰므로 특정 요청이 끊겨도 취소되지 않게 한다. 제한 시간은 client에 있다.
		s.cached, s.cacheErr = s.listPods(context.Background())
		s.cachedAt = time.Now()
		if s.cacheErr != nil {
			log.Printf("pod 목록 조회 실패: %v", s.cacheErr)
		}
	}
	return s.cached, s.cacheErr
}

// rank는 종료된 Pod와 종료 중인 Pod를 빼고 생성 순서대로 1번부터 번호를 매긴다.
// 단, 나 자신은 종료 중이어도 응답하고 있으므로 포함한다.
func rank(list podList, me string) []Pod {
	pods := []Pod{}
	for _, it := range list.Items {
		isMe := it.Metadata.Name == me
		done := it.Status.Phase == "Succeeded" || it.Status.Phase == "Failed"
		if !isMe && (done || it.Metadata.DeletionTimestamp != nil) {
			continue
		}
		pods = append(pods, Pod{
			Name: it.Metadata.Name, IP: it.Status.PodIP, Phase: it.Status.Phase,
			Created: it.Metadata.CreationTimestamp, Me: isMe,
		})
	}
	sort.Slice(pods, func(i, j int) bool {
		if !pods[i].Created.Equal(pods[j].Created) {
			return pods[i].Created.Before(pods[j].Created)
		}
		return pods[i].Name < pods[j].Name
	})
	for i := range pods {
		pods[i].Index = i + 1
	}
	return pods
}

func (s *server) info() Info {
	in := Info{Pod: s.pod, IP: s.ip, Node: s.node, Version: s.version, Pods: []Pod{}}
	pods, err := s.pods()
	if err != nil {
		in.Error = err.Error()
		return in
	}
	in.Pods, in.Total = pods, len(pods)
	for _, p := range pods {
		if p.Me {
			in.Index = p.Index
		}
	}
	return in
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /api/whoami", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Connection", "close")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(s.info())
	})
	mux.HandleFunc("GET /api/hit", s.handleHit)
	mux.HandleFunc("POST /api/burst", s.handleBurst)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		// Service는 TCP 연결 단위로 Pod를 고른다. 연결을 재사용하면 새로고침해도
		// 계속 같은 Pod만 나오므로 이 데모에서는 응답할 때마다 끊는다.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Connection", "close")
		w.Header().Set("Cache-Control", "no-store")
		if err := page.Execute(w, s.info()); err != nil {
			log.Printf("렌더링 실패: %v", err)
		}
	})
	return mux
}

func main() {
	s, err := newServer()
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: ":" + env("PORT", "8080"), Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		log.Printf("%s listening on %s (version %s)", s.pod, srv.Addr, s.version)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	// Service 엔드포인트에서 빠질 시간을 준 뒤 종료해야 롤링 업데이트 중 요청이 끊기지 않는다.
	log.Print("종료 신호 수신, 5초 뒤 종료")
	time.Sleep(5 * time.Second)
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(shutdown)
}
