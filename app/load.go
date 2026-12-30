package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// 브라우저는 한 주소에 동시에 6개 정도만 연결하므로 HPA가 움직일 만한 부하를 만들지 못한다.
// 그래서 브라우저는 "n번 보내라"는 요청만 하고, 실제 요청은 Pod가 클러스터 안에서 Service로 보낸다.
const (
	maxBurst    = 2500                   // 한 번에 보낼 수 있는 요청 수
	maxBursts   = 8                      // Pod 하나가 동시에 처리하는 burst 수
	burstConns  = 20                     // burst 하나가 여는 연결 수
	burstWindow = 800 * time.Millisecond // 요청을 이 시간에 나눠 보낸다
)

type burstResult struct {
	Hits    map[string]int `json:"hits"`    // Pod 이름별 응답 수
	Failed  int            `json:"failed"`  // 보냈지만 응답을 받지 못한 수
	Skipped int            `json:"skipped"` // 응답이 밀려 시간 안에 보내지 못한 수
}

// handleHit은 부하를 받는 쪽이다. 처리 내용은 /api/whoami와 같지만 연결을 재사용할 수 있고 Pod 이름만 돌려준다.
func (s *server) handleHit(w http.ResponseWriter, _ *http.Request) {
	json.NewEncoder(io.Discard).Encode(s.info())
	io.WriteString(w, s.pod)
}

func (s *server) handleBurst(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.URL.Query().Get("n"))
	if err != nil || n < 1 || n > maxBurst {
		http.Error(w, "n은 1부터 "+strconv.Itoa(maxBurst)+"까지", http.StatusBadRequest)
		return
	}
	select {
	case s.bursts <- struct{}{}:
		defer func() { <-s.bursts }()
	default:
		http.Error(w, "이미 처리 중인 트래픽이 많습니다", http.StatusTooManyRequests)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Connection", "close")
	json.NewEncoder(w).Encode(burst(r.Context(), s.loadURL, n))
}

// burst는 n번의 요청을 burstWindow 동안 고르게 보낸다.
// Service는 연결 단위로 Pod를 고르므로 burst마다 연결을 새로 열어 새로 생긴 Pod에도 요청이 가게 하고,
// burst 안에서는 연결을 재사용해 노드의 conntrack 테이블이 가득 차지 않게 한다.
func burst(ctx context.Context, target string, n int) burstResult {
	ctx, cancel := context.WithTimeout(ctx, burstWindow+3*time.Second)
	defer cancel()
	start := time.Now()
	jobs := make(chan int, n)
	for i := range n {
		jobs <- i
	}
	close(jobs)

	res := burstResult{Hits: map[string]int{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range min(n, burstConns) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 연결 하나씩을 따로 가져야 요청이 한두 연결로 몰리지 않는다.
			tr := &http.Transport{MaxConnsPerHost: 1}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr}
			hits, failed, skipped := map[string]int{}, 0, 0
			for i := range jobs {
				time.Sleep(time.Until(start.Add(burstWindow * time.Duration(i) / time.Duration(n))))
				if time.Since(start) > burstWindow+100*time.Millisecond || ctx.Err() != nil {
					skipped++
					continue
				}
				if pod, err := hit(ctx, client, target); err != nil {
					failed++
				} else {
					hits[pod]++
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for pod, c := range hits {
				res.Hits[pod] += c
			}
			res.Failed += failed
			res.Skipped += skipped
		}()
	}
	wg.Wait()
	return res
}

func hit(ctx context.Context, client *http.Client, target string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 256))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", errors.New(res.Status)
	}
	return string(body), nil
}
