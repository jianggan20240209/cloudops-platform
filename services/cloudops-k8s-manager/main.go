// cloudops-k8s-manager —— CloudOps 平台集群管理服务
//
// 设计取舍：**零第三方依赖**，直接说 Kubernetes REST API。
//   - 集群内运行：读 /var/run/secrets/kubernetes.io/serviceaccount/{token,ca.crt}
//   - 集群外调试：K8S_API_SERVER + K8S_TOKEN + K8S_CA_FILE，或 K8S_INSECURE=true
//
// 这样做的原因：本实验室 harbor 到公网的 Go module 代理不稳定，
// 引入 client-go 会让镜像构建在离线环境下失败；本服务只需要 list/get/patch/delete，
// 用 net/http + encoding/json 足够，构建可完全离线。
//
// 写操作默认关闭（WRITE_ENABLED=false），需显式开启才能重启/伸缩/删除 Pod。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const appName = "cloudops-k8s-manager"

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
	startedAt = time.Now()
)

type envelope map[string]any

func main() {
	addr := env("HTTP_ADDR", ":8080")

	kc, err := newKubeClient()
	if err != nil {
		logJSON("warn", "kube_client_init_failed", map[string]any{"error": err.Error()})
	} else {
		logJSON("info", "kube_client_ready", map[string]any{"api_server": kc.baseURL})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler)
	mux.HandleFunc("/readyz", readyzHandler)
	mux.HandleFunc("/api/healthz", healthzHandler)
	mux.HandleFunc("/api/readyz", readyzHandler)
	mux.HandleFunc("/api/v1/version", versionHandler)
	mux.HandleFunc("/metrics", metricsHandler)

	// 读接口
	mux.HandleFunc("/api/v1/k8s/nodes", wrap(kc, nodesHandler))
	mux.HandleFunc("/api/v1/k8s/nodes/", wrap(kc, nodeDetailHandler))
	mux.HandleFunc("/api/v1/k8s/namespaces", wrap(kc, namespacesHandler))
	mux.HandleFunc("/api/v1/k8s/pods", wrap(kc, podsHandler))
	mux.HandleFunc("/api/v1/k8s/pods/", wrap(kc, podDetailHandler))
	mux.HandleFunc("/api/v1/k8s/deployments", wrap(kc, deploymentsHandler))
	mux.HandleFunc("/api/v1/k8s/statefulsets", wrap(kc, statefulsetsHandler))
	mux.HandleFunc("/api/v1/k8s/daemonsets", wrap(kc, daemonsetsHandler))
	mux.HandleFunc("/api/v1/k8s/events", wrap(kc, eventsHandler))
	mux.HandleFunc("/api/v1/k8s/abnormal", wrap(kc, abnormalHandler))
	mux.HandleFunc("/api/v1/k8s/summary", wrap(kc, summaryHandler))

	// 扩展只读接口（集群资源面板 / 排障用）
	mux.HandleFunc("/api/v1/k8s/services", wrap(kc, servicesHandler))
	mux.HandleFunc("/api/v1/k8s/ingresses", wrap(kc, ingressesHandler))
	mux.HandleFunc("/api/v1/k8s/configmaps", wrap(kc, configmapsHandler))
	mux.HandleFunc("/api/v1/k8s/persistentvolumeclaims", wrap(kc, pvcsHandler))
	mux.HandleFunc("/api/v1/k8s/hpa", wrap(kc, hpaHandler))
	mux.HandleFunc("/api/v1/k8s/logs", wrap(kc, podLogsHandler))

	// 资源用量（metrics.k8s.io）：节点/ Pod 实时 CPU、内存
	mux.HandleFunc("/api/v1/k8s/metrics/nodes", wrap(kc, nodesMetricsHandler))
	mux.HandleFunc("/api/v1/k8s/metrics/pods", wrap(kc, podsMetricsHandler))

	// 重启自恢复体检（只读）：裸 Pod / 缩 0 / 就绪不足 / PDB 覆盖 / PV 回收策略
	mux.HandleFunc("/api/v1/k8s/boot-readiness", wrap(kc, bootReadinessHandler))

	// 平台功能体检（只读）：端点 / 存储 / 策略 / Argo 快照
	// 回答的是「功能是否真活着」，而不是「资源是否存在」。
	mux.HandleFunc("/api/v1/k8s/endpoints", wrap(kc, endpointsHandler))
	mux.HandleFunc("/api/v1/k8s/storage", wrap(kc, storageHandler))
	mux.HandleFunc("/api/v1/k8s/policies", wrap(kc, policiesHandler))
	mux.HandleFunc("/api/v1/k8s/argocd/apps", wrap(kc, argocdAppsHandler))

	// 写接口（WRITE_ENABLED=true 才生效）
	mux.HandleFunc("/api/v1/k8s/pods/delete", wrap(kc, podDeleteHandler))
	mux.HandleFunc("/api/v1/k8s/workloads/restart", wrap(kc, workloadRestartHandler))
	mux.HandleFunc("/api/v1/k8s/workloads/scale", wrap(kc, workloadScaleHandler))

	mux.HandleFunc("/", notFoundHandler)

	logJSON("info", "service_starting", map[string]any{
		"addr":          addr,
		"version":       version,
		"write_enabled": writeEnabled(),
	})
	if err := http.ListenAndServe(addr, requestLogger(mux)); err != nil {
		logJSON("error", "service_stopped", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

// ---------------------------------------------------------------- kube client

type kubeClient struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

func newKubeClient() (*kubeClient, error) {
	sa := "/var/run/secrets/kubernetes.io/serviceaccount"
	apiServer := strings.TrimSpace(os.Getenv("K8S_API_SERVER"))
	token := strings.TrimSpace(os.Getenv("K8S_TOKEN"))
	caFile := strings.TrimSpace(os.Getenv("K8S_CA_FILE"))

	if token == "" {
		if b, err := os.ReadFile(sa + "/token"); err == nil {
			token = strings.TrimSpace(string(b))
		}
	}
	if apiServer == "" {
		host := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST"))
		port := env("KUBERNETES_SERVICE_PORT", "443")
		if host != "" {
			apiServer = "https://" + host + ":" + port
		}
	}
	if caFile == "" {
		if _, err := os.Stat(sa + "/ca.crt"); err == nil {
			caFile = sa + "/ca.crt"
		}
	}
	if apiServer == "" {
		return nil, fmt.Errorf("no api server: set K8S_API_SERVER or run in cluster")
	}

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if env("K8S_INSECURE", "false") == "true" {
		tlsCfg.InsecureSkipVerify = true
	} else if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("parse ca: %s", caFile)
		}
		tlsCfg.RootCAs = pool
	}

	return &kubeClient{
		baseURL: strings.TrimRight(apiServer, "/"),
		token:   token,
		httpClient: &http.Client{
			Timeout:   20 * time.Second,
			Transport: &http.Transport{TLSClientConfig: tlsCfg, MaxIdleConnsPerHost: 8},
		},
	}, nil
}

func (k *kubeClient) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.baseURL+path, reader)
	if err != nil {
		return 0, nil, err
	}
	if k.token != "" {
		req.Header.Set("Authorization", "Bearer "+k.token)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, raw, err
}

func (k *kubeClient) get(ctx context.Context, path string, out any) error {
	code, raw, err := k.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if code >= 400 {
		return &apiError{code: code, body: strings.TrimSpace(string(raw))}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

type apiError struct {
	code int
	body string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("k8s api %d: %s", e.code, truncate(e.body, 300))
}

// ---------------------------------------------------------- k8s 对象最小结构

type objectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	Labels            map[string]string `json:"labels"`
	CreationTimestamp string            `json:"creationTimestamp"`
	Annotations       map[string]string `json:"annotations"`
	// OwnerReferences 用来判断「有没有 controller 托管」——裸 Pod 重启后不会重建，
	// /api/v1/k8s/boot-readiness 的体检项依赖这个字段。
	OwnerReferences []struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"ownerReferences"`
}

type nodeList struct {
	Items []struct {
		Metadata objectMeta `json:"metadata"`
		Spec     struct {
			Unschedulable bool `json:"unschedulable"`
			Taints        []struct {
				Key    string `json:"key"`
				Effect string `json:"effect"`
			} `json:"taints"`
		} `json:"spec"`
		Status struct {
			Capacity    map[string]string `json:"capacity"`
			Allocatable map[string]string `json:"allocatable"`
			Conditions  []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"conditions"`
			NodeInfo struct {
				KernelVersion           string `json:"kernelVersion"`
				OSImage                 string `json:"osImage"`
				ContainerRuntimeVersion string `json:"containerRuntimeVersion"`
				KubeletVersion          string `json:"kubeletVersion"`
			} `json:"nodeInfo"`
		} `json:"status"`
	} `json:"items"`
}

type podList struct {
	Items []pod `json:"items"`
}

type pod struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		NodeName           string `json:"nodeName"`
		ServiceAccountName string `json:"serviceAccountName"`
		Containers         []struct {
			Name  string `json:"name"`
			Image string `json:"image"`
		} `json:"containers"`
		InitContainers []struct {
			Name  string `json:"name"`
			Image string `json:"image"`
		} `json:"initContainers"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		HostIP     string `json:"hostIP"`
		PodIP      string `json:"podIP"`
		QOSClass   string `json:"qosClass"`
		StartTime  string `json:"startTime"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
		ContainerStatuses []containerStatus `json:"containerStatuses"`
		InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

type containerStatus struct {
	Name         string `json:"name"`
	Image        string `json:"image"`
	Ready        bool   `json:"ready"`
	RestartCount int    `json:"restartCount"`
	State        struct {
		Waiting *struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"waiting"`
		Running *struct {
			StartedAt string `json:"startedAt"`
		} `json:"running"`
		Terminated *struct {
			Reason     string `json:"reason"`
			ExitCode   int    `json:"exitCode"`
			FinishedAt string `json:"finishedAt"`
			Message    string `json:"message"`
		} `json:"terminated"`
	} `json:"state"`
	LastState struct {
		Terminated *struct {
			Reason   string `json:"reason"`
			ExitCode int    `json:"exitCode"`
		} `json:"terminated"`
	} `json:"lastState"`
}

type workloadList struct {
	Items []workload `json:"items"`
}

type workload struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		Replicas *int32 `json:"replicas"`
		Template struct {
			Spec struct {
				Containers []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		Replicas          int32 `json:"replicas"`
		ReadyReplicas     int32 `json:"readyReplicas"`
		AvailableReplicas int32 `json:"availableReplicas"`
		UpdatedReplicas   int32 `json:"updatedReplicas"`
	} `json:"status"`
}

// -------------------------------------------------------------- 读接口实现

func nodesHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	var nl nodeList
	if err := k.get(r.Context(), "/api/v1/nodes", &nl); err != nil {
		writeAPIError(w, err)
		return
	}

	type nodeView struct {
		Name       string            `json:"name"`
		Ready      bool              `json:"ready"`
		Roles      []string          `json:"roles"`
		Unsched    bool              `json:"unschedulable"`
		Taints     []string          `json:"taints"`
		CPU        string            `json:"cpu"`
		Memory     string            `json:"memory"`
		Pods       string            `json:"pods"`
		Kernel     string            `json:"kernel"`
		OS         string            `json:"os"`
		Runtime    string            `json:"runtime"`
		Kubelet    string            `json:"kubelet"`
		Conditions map[string]string `json:"conditions"`
		Age        string            `json:"age"`
	}

	out := make([]nodeView, 0, len(nl.Items))
	ready, notReady := 0, 0
	for _, n := range nl.Items {
		v := nodeView{
			Name:       n.Metadata.Name,
			Unsched:    n.Spec.Unschedulable,
			CPU:        n.Status.Allocatable["cpu"],
			Memory:     n.Status.Allocatable["memory"],
			Pods:       n.Status.Allocatable["pods"],
			Kernel:     n.Status.NodeInfo.KernelVersion,
			OS:         n.Status.NodeInfo.OSImage,
			Runtime:    n.Status.NodeInfo.ContainerRuntimeVersion,
			Kubelet:    n.Status.NodeInfo.KubeletVersion,
			Conditions: map[string]string{},
		}
		for _, c := range n.Status.Conditions {
			v.Conditions[c.Type] = c.Status
			if c.Type == "Ready" {
				v.Ready = c.Status == "True"
			}
		}
		for k2 := range n.Metadata.Labels {
			const p = "node-role.kubernetes.io/"
			if strings.HasPrefix(k2, p) {
				v.Roles = append(v.Roles, strings.TrimPrefix(k2, p))
			}
		}
		for _, t := range n.Spec.Taints {
			v.Taints = append(v.Taints, t.Key+":"+t.Effect)
		}
		v.Age = humanAge(n.Metadata.CreationTimestamp)
		if v.Ready {
			ready++
		} else {
			notReady++
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	writeJSON(w, http.StatusOK, envelope{
		"total":    len(out),
		"ready":    ready,
		"notReady": notReady,
		"nodes":    out,
	})
}

func nodeDetailHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/k8s/nodes/"), "/")
	if name == "" || strings.Contains(name, "/") {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "invalid_node_name"})
		return
	}
	var raw map[string]any
	if err := k.get(r.Context(), "/api/v1/nodes/"+url.PathEscape(name), &raw); err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, envelope{"node": raw})
}

func namespacesHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	var nsList struct {
		Items []struct {
			Metadata objectMeta `json:"metadata"`
			Status   struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), "/api/v1/namespaces", &nsList); err != nil {
		writeAPIError(w, err)
		return
	}
	type nsView struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Age    string `json:"age"`
	}
	out := make([]nsView, 0, len(nsList.Items))
	for _, n := range nsList.Items {
		out = append(out, nsView{Name: n.Metadata.Name, Status: n.Status.Phase, Age: humanAge(n.Metadata.CreationTimestamp)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, envelope{"total": len(out), "namespaces": out})
}

func podsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	q := r.URL.Query()
	ns := q.Get("namespace")
	node := q.Get("node")
	phase := q.Get("phase")

	// 未指定 namespace 时查全集群，但限制单页大小，避免一次拉回上万条
	path := "/api/v1/pods"
	limit := 0
	if ns != "" {
		path = "/api/v1/namespaces/" + url.PathEscape(ns) + "/pods"
	} else if q.Get("limit") != "" {
		limit, _ = strconv.Atoi(q.Get("limit"))
	}
	var pl podList
	if err := k.get(r.Context(), path, &pl); err != nil {
		writeAPIError(w, err)
		return
	}

	views := make([]podView, 0, len(pl.Items))
	for i := range pl.Items {
		p := &pl.Items[i]
		if node != "" && p.Spec.NodeName != node {
			continue
		}
		if phase != "" && !strings.EqualFold(p.Status.Phase, phase) {
			continue
		}
		views = append(views, toPodView(p))
		if limit > 0 && len(views) >= limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, envelope{
		"total":     len(views),
		"namespace": ns,
		"pods":      views,
	})
}

type podView struct {
	Name       string   `json:"name"`
	Namespace  string   `json:"namespace"`
	Node       string   `json:"node"`
	Phase      string   `json:"phase"`
	Ready      string   `json:"ready"`
	Restarts   int      `json:"restarts"`
	Reason     string   `json:"reason,omitempty"`
	Images     []string `json:"images"`
	PodIP      string   `json:"podIp"`
	QOS        string   `json:"qos"`
	Age        string   `json:"age"`
	Abnormal   bool     `json:"abnormal"`
	Flapping   bool     `json:"flapping,omitempty"`
	LastExit   int      `json:"lastExitCode,omitempty"`
	LastReason string   `json:"lastReason,omitempty"`
}

func toPodView(p *pod) podView {
	v := podView{
		Name:      p.Metadata.Name,
		Namespace: p.Metadata.Namespace,
		Node:      p.Spec.NodeName,
		Phase:     p.Status.Phase,
		PodIP:     p.Status.PodIP,
		QOS:       p.Status.QOSClass,
		Age:       humanAge(p.Metadata.CreationTimestamp),
	}
	readyCount := 0
	total := len(p.Status.ContainerStatuses)
	for _, cs := range p.Status.ContainerStatuses {
		if cs.Ready {
			readyCount++
		}
		if cs.RestartCount > v.Restarts {
			v.Restarts = cs.RestartCount
		}
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
			v.Reason = cs.State.Waiting.Reason
		}
		if cs.LastState.Terminated != nil {
			v.LastExit = cs.LastState.Terminated.ExitCode
			v.LastReason = cs.LastState.Terminated.Reason
		}
	}
	v.Ready = fmt.Sprintf("%d/%d", readyCount, total)
	for _, c := range p.Spec.Containers {
		v.Images = append(v.Images, c.Image)
	}
	v.Abnormal = isAbnormalPod(&v, p)
	return v
}

// isAbnormalPod 判定“此刻是否需要人管”。
//
// 设计原则（2026-12-28 修正）：
//
//	只看**当前**是否坏了，不看历史重启次数。原因：本实验室的 Pod 普遍跑了 100+ 天，
//	Longhorn CSI / Cilium 这类东西累积 50~70 次重启很常见，但它们现在 Running 3/3 健康。
//	把「重启次数多」直接当异常会让 145 个 Pod 全部报警，真正的故障被淹没。
//
// 历史重启多但当前健康的单独标记为 Flapping，供人按需关注，不计入 abnormal。
func isAbnormalPod(v *podView, p *pod) bool {
	// 已正常结束（Job/CronJob）不算异常
	if p.Status.Phase == "Succeeded" {
		return false
	}

	// 1) 有容器的当前状态是坏的（CrashLoop / ImagePull / OOM / Error 等）
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Waiting != nil && !isTransitionalWait(cs.State.Waiting.Reason) {
			return true
		}
		if cs.State.Terminated != nil {
			// Running 相位下出现 Terminated 说明正在重启循环
			if cs.State.Terminated.ExitCode != 0 {
				return true
			}
		}
	}
	for _, cs := range p.Status.InitContainerStatuses {
		if cs.State.Waiting != nil && !isTransitionalWait(cs.State.Waiting.Reason) {
			return true
		}
	}

	// 2) 相位不是 Running（Pending / Failed / Unknown）
	// 例外：Pending 但等待原因全是正常过渡态（ContainerCreating / PodInitializing，
	// 或还没有 containerStatus：刚调度、卷还在挂载）时属于创建中，不应报警，
	// 否则每次滚动发布会瞬间刷出大量假异常。
	if p.Status.Phase != "Running" {
		if p.Status.Phase == "Pending" && allWaitingTransitional(p) {
			return false
		}
		return true
	}

	// 3) Running 但有容器没就绪
	if len(p.Status.ContainerStatuses) > 0 {
		for _, cs := range p.Status.ContainerStatuses {
			if !cs.Ready {
				return true
			}
		}
	}

	// 当前健康 → 不算异常；历史重启多的标记为 flapping 供参考
	if v.Restarts >= 5 {
		v.Flapping = true
	}
	return false
}

// isTransitionalWait 判断等待原因是否属于正常过渡态。
func isTransitionalWait(reason string) bool {
	switch reason {
	case "", "ContainerCreating", "PodInitializing":
		return true
	}
	return false
}

// allWaitingTransitional 判断一个 Pending Pod 是否只是「还在创建中」。
// 返回 false 表示存在至少一个真实的失败等待态（如 ImagePullBackOff / CreateContainerError）。
func allWaitingTransitional(p *pod) bool {
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Waiting == nil {
			// Pending 下容器既没 Waiting 也没 Terminated，说明状态还没上报
			if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
				return false
			}
			continue
		}
		if !isTransitionalWait(cs.State.Waiting.Reason) {
			return false
		}
	}
	for _, cs := range p.Status.InitContainerStatuses {
		if cs.State.Waiting != nil && !isTransitionalWait(cs.State.Waiting.Reason) {
			return false
		}
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			return false
		}
	}
	return true
}

func podDetailHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/k8s/pods/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "path_must_be_pods/{namespace}/{name}"})
		return
	}
	ns, name := parts[0], parts[1]
	path := "/api/v1/namespaces/" + url.PathEscape(ns) + "/pods/" + url.PathEscape(name)
	var p pod
	if err := k.get(r.Context(), path, &p); err != nil {
		writeAPIError(w, err)
		return
	}

	// 顺带把该 Pod 相关事件带出来，排障时最常用
	var evList struct {
		Items []struct {
			Type           string `json:"type"`
			Reason         string `json:"reason"`
			Message        string `json:"message"`
			Count          int    `json:"count"`
			LastTimestamp  string `json:"lastTimestamp"`
			FirstTimestamp string `json:"firstTimestamp"`
			InvolvedObject struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"involvedObject"`
		} `json:"items"`
	}
	_ = k.get(r.Context(), "/api/v1/namespaces/"+url.PathEscape(ns)+"/events?fieldSelector="+
		url.QueryEscape("involvedObject.name="+name), &evList)

	writeJSON(w, http.StatusOK, envelope{
		"pod":    toPodView(&p),
		"spec":   p.Spec,
		"status": p.Status,
		"events": evList.Items,
	})
}

func deploymentsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	listWorkloads(k, w, r, "deployments")
}
func statefulsetsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	listWorkloads(k, w, r, "statefulsets")
}
func daemonsetsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	listWorkloads(k, w, r, "daemonsets")
}

func listWorkloads(k *kubeClient, w http.ResponseWriter, r *http.Request, kind string) {
	if !requireGET(w, r) {
		return
	}
	ns := r.URL.Query().Get("namespace")
	path := "/apis/apps/v1/" + kind
	if ns != "" {
		path = "/apis/apps/v1/namespaces/" + url.PathEscape(ns) + "/" + kind
	}
	var wl workloadList
	if err := k.get(r.Context(), path, &wl); err != nil {
		writeAPIError(w, err)
		return
	}
	type view struct {
		Name      string   `json:"name"`
		Namespace string   `json:"namespace"`
		Desired   int32    `json:"desired"`
		Ready     int32    `json:"ready"`
		Available int32    `json:"available"`
		Images    []string `json:"images"`
		Healthy   bool     `json:"healthy"`
		Age       string   `json:"age"`
	}
	out := make([]view, 0, len(wl.Items))
	for _, it := range wl.Items {
		v := view{
			Name:      it.Metadata.Name,
			Namespace: it.Metadata.Namespace,
			Ready:     it.Status.ReadyReplicas,
			Available: it.Status.AvailableReplicas,
			Age:       humanAge(it.Metadata.CreationTimestamp),
		}
		if it.Spec.Replicas != nil {
			v.Desired = *it.Spec.Replicas
		} else if kind == "daemonsets" {
			v.Desired = it.Status.Replicas
		}
		for _, c := range it.Spec.Template.Spec.Containers {
			v.Images = append(v.Images, c.Image)
		}
		v.Healthy = v.Ready >= v.Desired && v.Desired > 0
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	writeJSON(w, http.StatusOK, envelope{"kind": kind, "total": len(out), "items": out})
}

func eventsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	q := r.URL.Query()
	ns := q.Get("namespace")
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	path := "/api/v1/events?limit=" + strconv.Itoa(limit*3)
	if ns != "" {
		path = "/api/v1/namespaces/" + url.PathEscape(ns) + "/events?limit=" + strconv.Itoa(limit*3)
	}
	var evList struct {
		Items []struct {
			Type           string `json:"type"`
			Reason         string `json:"reason"`
			Message        string `json:"message"`
			Count          int    `json:"count"`
			LastTimestamp  string `json:"lastTimestamp"`
			FirstTimestamp string `json:"firstTimestamp"`
			InvolvedObject struct {
				Kind      string `json:"kind"`
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"involvedObject"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), path, &evList); err != nil {
		writeAPIError(w, err)
		return
	}

	type view struct {
		Type      string `json:"type"`
		Reason    string `json:"reason"`
		Message   string `json:"message"`
		Count     int    `json:"count"`
		LastTime  string `json:"lastTime"`
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	out := make([]view, 0, len(evList.Items))
	for _, e := range evList.Items {
		ts := e.LastTimestamp
		if ts == "" {
			ts = e.FirstTimestamp
		}
		out = append(out, view{
			Type: e.Type, Reason: e.Reason, Message: e.Message, Count: e.Count,
			LastTime: ts, Kind: e.InvolvedObject.Kind,
			Name: e.InvolvedObject.Name, Namespace: e.InvolvedObject.Namespace,
		})
	}
	// 新的在前
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastTime > out[j].LastTime })
	if len(out) > limit {
		out = out[:limit]
	}
	warnings := 0
	for _, e := range out {
		if e.Type == "Warning" {
			warnings++
		}
	}
	writeJSON(w, http.StatusOK, envelope{
		"total":    len(out),
		"warnings": warnings,
		"events":   out,
	})
}

// abnormalHandler 是整个服务的核心：一次性回答“集群现在哪里不正常”。
func abnormalHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	var pl podList
	if err := k.get(r.Context(), "/api/v1/pods", &pl); err != nil {
		writeAPIError(w, err)
		return
	}
	var nl nodeList
	if err := k.get(r.Context(), "/api/v1/nodes", &nl); err != nil {
		writeAPIError(w, err)
		return
	}

	badPods := make([]podView, 0)
	flappingPods := make([]podView, 0)
	reasons := map[string]int{}
	for i := range pl.Items {
		p := &pl.Items[i]
		v := toPodView(p)
		if v.Flapping {
			flappingPods = append(flappingPods, v)
		}
		if !v.Abnormal {
			continue
		}
		badPods = append(badPods, v)
		key := v.Reason
		if key == "" {
			key = v.Phase
		}
		reasons[key]++
	}
	sort.Slice(badPods, func(i, j int) bool { return badPods[i].Restarts > badPods[j].Restarts })
	sort.Slice(flappingPods, func(i, j int) bool { return flappingPods[i].Restarts > flappingPods[j].Restarts })
	// flapping 列表只回前 20 个，避免响应过大
	if len(flappingPods) > 20 {
		flappingPods = flappingPods[:20]
	}

	type nodeIssue struct {
		Name  string `json:"name"`
		Issue string `json:"issue"`
	}
	var badNodes []nodeIssue
	for _, n := range nl.Items {
		for _, c := range n.Status.Conditions {
			if c.Type == "Ready" {
				if c.Status != "True" {
					badNodes = append(badNodes, nodeIssue{Name: n.Metadata.Name, Issue: "NotReady"})
				}
				continue
			}
			// MemoryPressure / DiskPressure / PIDPressure / NetworkUnavailable 为 True 都是问题
			if c.Status == "True" {
				badNodes = append(badNodes, nodeIssue{Name: n.Metadata.Name, Issue: c.Type})
			}
		}
	}

	status := "healthy"
	switch {
	case len(badPods) > 0 || len(badNodes) > 0:
		status = "degraded"
	case len(reasons) > 0:
		status = "watch"
	}

	writeJSON(w, http.StatusOK, envelope{
		"status":           status,
		"abnormal_pods":    len(badPods),
		"abnormal_nodes":   len(badNodes),
		"flapping_pods":    len(flappingPods),
		"reason_breakdown": reasons,
		"pods":             badPods,
		"nodes":            badNodes,
		"flapping":         flappingPods,
		"checked_at":       time.Now().UTC().Format(time.RFC3339),
	})
}

func summaryHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	var pl podList
	if err := k.get(r.Context(), "/api/v1/pods", &pl); err != nil {
		writeAPIError(w, err)
		return
	}
	var nl nodeList
	if err := k.get(r.Context(), "/api/v1/nodes", &nl); err != nil {
		writeAPIError(w, err)
		return
	}

	phaseCount := map[string]int{}
	nsCount := map[string]int{}
	restarts := 0
	abnormal := 0
	for i := range pl.Items {
		p := &pl.Items[i]
		phaseCount[p.Status.Phase]++
		nsCount[p.Metadata.Namespace]++
		v := toPodView(p)
		restarts += v.Restarts
		if v.Abnormal {
			abnormal++
		}
	}
	readyNodes := 0
	for _, n := range nl.Items {
		for _, c := range n.Status.Conditions {
			if c.Type == "Ready" && c.Status == "True" {
				readyNodes++
			}
		}
	}

	writeJSON(w, http.StatusOK, envelope{
		"nodes": map[string]any{"total": len(nl.Items), "ready": readyNodes, "notReady": len(nl.Items) - readyNodes},
		"pods": map[string]any{
			"total":            len(pl.Items),
			"byPhase":          phaseCount,
			"abnormal":         abnormal,
			"totalRestarts":    restarts,
			"namespaceTopTen":  topN(nsCount, 10),
		},
		"generatedAt": time.Now().UTC().Format(time.RFC3339),
	})
}

// ------------------------------------------------------------- 写接口实现

func podDeleteHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if !writeEnabled() {
		writeJSON(w, http.StatusForbidden, envelope{
			"error":   "write_disabled",
			"message": "设置 WRITE_ENABLED=true 后才能删除 Pod",
		})
		return
	}
	var req struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		GraceSec  int    `json:"gracePeriodSeconds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.Namespace == "" || req.Name == "" {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "namespace_and_name_required"})
		return
	}
	if req.GraceSec <= 0 {
		req.GraceSec = 30
	}
	body := map[string]any{
		"apiVersion":         "v1",
		"kind":               "DeleteOptions",
		"gracePeriodSeconds": req.GraceSec,
	}
	path := "/api/v1/namespaces/" + url.PathEscape(req.Namespace) + "/pods/" + url.PathEscape(req.Name)
	code, raw, err := k.do(r.Context(), http.MethodDelete, path, body)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, envelope{"error": "upstream_error", "message": err.Error()})
		return
	}
	if code >= 400 {
		writeJSON(w, code, envelope{"error": "k8s_error", "message": truncate(string(raw), 400)})
		return
	}
	logJSON("warn", "pod_deleted", map[string]any{"namespace": req.Namespace, "name": req.Name, "remote": r.RemoteAddr})
	writeJSON(w, http.StatusOK, envelope{"deleted": req.Namespace + "/" + req.Name})
}

func workloadRestartHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if !writeEnabled() {
		writeJSON(w, http.StatusForbidden, envelope{"error": "write_disabled", "message": "设置 WRITE_ENABLED=true 后才能做滚动重启"})
		return
	}
	var req struct {
		Kind      string `json:"kind"`
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
		return
	}
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	if req.Kind == "" {
		req.Kind = "deployment"
	}
	plural, ok := map[string]string{
		"deployment": "deployments", "statefulset": "statefulsets", "daemonset": "daemonsets",
	}[req.Kind]
	if !ok {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "unsupported_kind", "allowed": []string{"deployment", "statefulset", "daemonset"}})
		return
	}
	if req.Namespace == "" || req.Name == "" {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "namespace_and_name_required"})
		return
	}

	stamp := time.Now().UTC().Format(time.RFC3339)
	patch := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]string{
						"kubectl.kubernetes.io/restartedAt": stamp,
						"cloudops.jianggan.cn/restartedBy":  "cloudops-k8s-manager",
					},
				},
			},
		},
	}
	body, _ := json.Marshal(patch)
	path := "/apis/apps/v1/namespaces/" + url.PathEscape(req.Namespace) + "/" + plural + "/" + url.PathEscape(req.Name)
	code, raw, err := k.do(r.Context(), http.MethodPatch, path, json.RawMessage(body))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, envelope{"error": "upstream_error", "message": err.Error()})
		return
	}
	if code >= 400 {
		writeJSON(w, code, envelope{"error": "k8s_error", "message": truncate(string(raw), 400)})
		return
	}
	logJSON("warn", "workload_restarted", map[string]any{"kind": req.Kind, "namespace": req.Namespace, "name": req.Name})
	writeJSON(w, http.StatusOK, envelope{
		"restarted":  req.Namespace + "/" + req.Kind + "/" + req.Name,
		"restartedAt": stamp,
	})
}

func workloadScaleHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if !writeEnabled() {
		writeJSON(w, http.StatusForbidden, envelope{"error": "write_disabled", "message": "设置 WRITE_ENABLED=true 后才能伸缩副本"})
		return
	}
	var req struct {
		Kind      string `json:"kind"`
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		Replicas  *int32 `json:"replicas"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "invalid_json", "message": err.Error()})
		return
	}
	if req.Replicas == nil {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "replicas_required"})
		return
	}
	if *req.Replicas < 0 || *req.Replicas > 100 {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "replicas_out_of_range", "allowed": "0..100"})
		return
	}
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	if req.Kind == "" {
		req.Kind = "deployment"
	}
	plural, ok := map[string]string{"deployment": "deployments", "statefulset": "statefulsets"}[req.Kind]
	if !ok {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "unsupported_kind", "allowed": []string{"deployment", "statefulset"}})
		return
	}
	if req.Namespace == "" || req.Name == "" {
		writeJSON(w, http.StatusBadRequest, envelope{"error": "namespace_and_name_required"})
		return
	}
	body, _ := json.Marshal(map[string]any{"spec": map[string]any{"replicas": *req.Replicas}})
	path := "/apis/apps/v1/namespaces/" + url.PathEscape(req.Namespace) + "/" + plural + "/" + url.PathEscape(req.Name) + "/scale"
	code, raw, err := k.do(r.Context(), http.MethodPatch, path, json.RawMessage(body))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, envelope{"error": "upstream_error", "message": err.Error()})
		return
	}
	if code >= 400 {
		writeJSON(w, code, envelope{"error": "k8s_error", "message": truncate(string(raw), 400)})
		return
	}
	logJSON("warn", "workload_scaled", map[string]any{
		"kind": req.Kind, "namespace": req.Namespace, "name": req.Name, "replicas": *req.Replicas,
	})
	writeJSON(w, http.StatusOK, envelope{
		"scaled":    req.Namespace + "/" + req.Kind + "/" + req.Name,
		"replicas":  *req.Replicas,
	})
}

// ------------------------------------------------------------------ helpers

func wrap(k *kubeClient, h func(*kubeClient, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if k == nil {
			writeJSON(w, http.StatusServiceUnavailable, envelope{
				"error":   "kube_client_unavailable",
				"message": "服务未能初始化 Kubernetes 客户端，检查 K8S_API_SERVER / K8S_TOKEN / K8S_CA_FILE",
			})
			return
		}
		h(k, w, r)
	}
}

func writeEnabled() bool {
	return env("WRITE_ENABLED", "false") == "true"
}

func requireGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return false
	}
	return true
}

func writeAPIError(w http.ResponseWriter, err error) {
	if ae, ok := err.(*apiError); ok {
		// 把 k8s 的 403/404 原样透出，便于排 RBAC
		code := ae.code
		if code < 400 || code > 599 {
			code = http.StatusBadGateway
		}
		writeJSON(w, code, envelope{"error": "k8s_api_error", "status": ae.code, "message": truncate(ae.body, 500)})
		return
	}
	writeJSON(w, http.StatusBadGateway, envelope{"error": "upstream_unreachable", "message": truncate(err.Error(), 500)})
}

func topN(m map[string]int, n int) map[string]int {
	type kv struct {
		k string
		v int
	}
	arr := make([]kv, 0, len(m))
	for k, v := range m {
		arr = append(arr, kv{k, v})
	}
	sort.Slice(arr, func(i, j int) bool {
		if arr[i].v != arr[j].v {
			return arr[i].v > arr[j].v
		}
		return arr[i].k < arr[j].k
	})
	if len(arr) > n {
		arr = arr[:n]
	}
	out := make(map[string]int, len(arr))
	for _, e := range arr {
		out[e.k] = e.v
	}
	return out
}

func humanAge(ts string) string {
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ""
	}
	return humanDuration(time.Since(t))
}

func humanDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%dh", int(d.Hours()/24), int(d.Hours())%24)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func notFoundHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, envelope{
		"error":   "not_found",
		"message": "route not found",
		"path":    r.URL.Path,
	})
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, envelope{
		"error":   "method_not_allowed",
		"message": "allowed: " + allow,
	})
}

func healthzHandler(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, envelope{
		"status":  "ok",
		"service": appName,
		"time":    time.Now().UTC().Format(time.RFC3339),
	})
}

func readyzHandler(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, envelope{"status": "ready", "service": appName})
}

func versionHandler(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, envelope{
		"service":        appName,
		"version":        version,
		"commit":         commit,
		"build_time":     buildTime,
		"uptime_sec":     int64(time.Since(startedAt).Seconds()),
		"write_enabled":  writeEnabled(),
	})
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w, "# HELP cloudops_k8s_manager_info Build information.\n")
	_, _ = fmt.Fprintf(w, "# TYPE cloudops_k8s_manager_info gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_k8s_manager_info{version=%q,commit=%q} 1\n", version, commit)
	_, _ = fmt.Fprintf(w, "# HELP cloudops_k8s_manager_uptime_seconds Uptime in seconds.\n")
	_, _ = fmt.Fprintf(w, "# TYPE cloudops_k8s_manager_uptime_seconds gauge\n")
	_, _ = fmt.Fprintf(w, "cloudops_k8s_manager_uptime_seconds %.0f\n", time.Since(startedAt).Seconds())
}

func writeJSON(w http.ResponseWriter, status int, payload envelope) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		logJSON("error", "write_response_failed", map[string]any{"error": err.Error()})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		requestID := firstNonEmpty(r.Header.Get("X-Request-Id"), newID())
		w.Header().Set("X-Request-Id", requestID)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if isProbePath(r.URL.Path) {
			return
		}
		logJSON("info", "http_request", map[string]any{
			"method":      r.Method,
			"path":        r.URL.Path,
			"status":      rec.status,
			"duration_ms": time.Since(start).Milliseconds(),
			"request_id":  requestID,
		})
	})
}

func isProbePath(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/api/healthz", "/api/readyz", "/metrics":
		return true
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func logJSON(level, msg string, fields map[string]any) {
	payload := map[string]any{
		"level": level,
		"msg":   msg,
		"app":   appName,
		"time":  time.Now().UTC().Format(time.RFC3339Nano),
	}
	for k, v := range fields {
		payload[k] = v
	}
	b, err := json.Marshal(payload)
	if err != nil {
		log.Printf(`{"level":"error","msg":"log_marshal_failed","app":%q}`, appName)
		return
	}
	fmt.Fprintln(os.Stdout, string(b))
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// nowRFC3339 统一时间戳格式，避免各 handler 各写一套。
func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}
