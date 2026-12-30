# whoami-pod

접속하면 "3개 중 2번째 Pod"처럼 요청을 받은 Pod의 순번을 보여주는 WAS. GitHub → ArgoCD로 배포한다.

```
git push (app/)
  → GitHub Actions: 테스트 → 이미지 빌드 → ghcr.io push → k8s/kustomization.yaml 태그 커밋
  → ArgoCD(클러스터 안): Git 변경 감지 → 클러스터에 적용
```

클러스터가 GitHub를 보러 나가는 방식이라, 공인 IP나 인바운드 포트 개방이 필요 없다.

| 경로 | 내용 |
|---|---|
| `app/` | Go WAS, Dockerfile |
| `k8s/` | Deployment, Service, RBAC, HPA (ArgoCD가 보는 폴더) |
| `argocd/application.yaml` | ArgoCD에 등록할 앱 |
| `.github/workflows/build.yaml` | 이미지 빌드와 태그 갱신 |

## 배포 순서

### 1. GitHub에 올리기

GitHub에서 **public** 저장소 `whoami-pod`를 빈 상태로 만든 뒤:

```bash
sed -i 's/YOUR_GITHUB_ID/본인아이디/' argocd/application.yaml
git init -b main
git add .
git commit -m "init"
git remote add origin https://github.com/본인아이디/whoami-pod.git
git push -u origin main
```

Actions 탭에서 build가 초록색이 되고 `deploy: xxxxxxx` 커밋이 생길 때까지 기다린다.

### 2. 이미지를 public으로

GitHub 프로필 → Packages → `whoami-pod` → Package settings에서 visibility를 확인하고, private이면 Public으로 바꾼다.
private이면 클러스터에서 `ImagePullBackOff`가 난다. (private을 유지하려면 `imagePullSecrets`가 필요하다.)

### 3. 단일 노드 taint 제거

kubeadm은 컨트롤 플레인에 일반 Pod를 띄우지 않는다. 워커가 없다면 풀어야 한다.

```bash
kubectl taint nodes --all node-role.kubernetes.io/control-plane-
```

### 4. ArgoCD 설치

```bash
kubectl create namespace argocd
kubectl apply -n argocd --server-side --force-conflicts \
  -f https://raw.githubusercontent.com/argoproj/argo-cd/stable/manifests/install.yaml
kubectl -n argocd wait --for=condition=Available deploy --all --timeout=300s
```

UI 접속 (id는 `admin`):

```bash
kubectl -n argocd get secret argocd-initial-admin-secret -o jsonpath='{.data.password}' | base64 -d; echo
kubectl -n argocd port-forward svc/argocd-server 8443:443
# https://localhost:8443
```

### 5. metrics-server 설치

HPA가 CPU 사용률을 읽으려면 필요하다. `kubectl top nodes`가 이미 동작하면 건너뛴다.

```bash
kubectl apply -f https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml
# kubeadm 기본 설정은 kubelet 인증서가 자체 서명이라 검증을 꺼야 한다 (실습용)
kubectl -n kube-system patch deploy metrics-server --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--kubelet-insecure-tls"}]'
kubectl top nodes
```

### 6. 앱 등록

```bash
kubectl apply -f argocd/application.yaml
kubectl -n argocd get application whoami-pod
kubectl -n whoami get pods -o wide
```

`http://<노드IP>:30080`으로 접속한다. 노드에 직접 닿지 않으면 게이트웨이를 거쳐 터널을 연다.

```bash
ssh -L 30080:<노드IP>:30080 <게이트웨이>
# http://localhost:30080
```

## 화면에서 HPA 확인하기

"초당 요청"과 "시간(초)"을 정하고 **트래픽 보내기**를 누르면 초당 응답 수와 Pod 개수가 그래프로 그려진다. 초당 요청은 보내는 중에도 바꿀 수 있다.

- 브라우저는 동시에 여는 연결 수가 적어 큰 부하를 만들지 못한다. 그래서 요청은 Pod가 클러스터 안에서 Service로 보낸다(`POST /api/burst`). 요청을 만드는 CPU도 Pod 사용량에 포함된다.
- HPA는 밀린 응답이 아니라 CPU 평균을 보고 움직이므로 1분 이상 보내야 한다. 늘어나지 않으면 `kubectl -n whoami get hpa`의 TARGETS를 확인한다. `<unknown>`이면 metrics-server 문제다.
- 트래픽이 끝나도 5초마다 Pod 개수를 확인하므로, 화면을 열어 두면 줄어드는 과정도 보인다.
- Pod 목록은 Pod마다 1초 동안 재사용하므로, 초당 요청을 올려도 쿠버네티스 API 서버 부하는 거의 늘지 않는다.
- 이 화면에 접속할 수 있는 사람은 누구나 부하를 줄 수 있다. 외부에 공개하지 않는다.

## 해볼 만한 실험

```bash
# 어떤 Pod가 응답하는지 30번 확인
for i in $(seq 30); do curl -s http://<노드IP>:30080/api/whoami | grep -o '"index":[0-9]*' | head -1; done | sort | uniq -c

# Pod를 지우면 새 Pod가 마지막 순번으로 들어온다
kubectl -n whoami delete pod <이름>

# 화면의 "트래픽 보내기" 대신 클러스터 안에서 부하를 줄 수도 있다.
# 부하를 주면 HPA가 Pod를 늘리고, 멈추면 2분 뒤부터 30초에 1개씩 3개까지 삭제한다
kubectl -n whoami run load --image=busybox:1.37 --restart=Never -- \
  sh -c 'while true; do wget -qO- http://whoami-pod/api/whoami >/dev/null; done'
kubectl -n whoami get hpa whoami-hpa -w
kubectl -n whoami delete pod load   # 부하 중지
```

개수 범위를 바꾸려면 `k8s/hpa.yaml`의 `minReplicas`와 `maxReplicas`를 고쳐서 push한다. ArgoCD는 기본 설정에서 몇 분 간격으로 Git을 확인하며, UI의 Refresh로 바로 반영할 수 있다.
Actions가 태그를 커밋하므로 다음 push 전에는 `git pull --rebase`를 먼저 한다.

## 순번의 의미

Deployment의 Pod에는 원래 순번이 없다. 이 앱은 ServiceAccount 권한으로 같은 라벨의 Pod 목록을 조회해 생성 시각순(같으면 이름순)으로 번호를 매긴다. 그래서 Pod가 교체되면 번호도 바뀐다. `app-0`, `app-1`처럼 고정된 번호가 필요하면 StatefulSet을 쓴다.
