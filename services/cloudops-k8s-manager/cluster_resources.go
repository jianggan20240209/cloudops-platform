// cluster_resources.go —— cloudops-k8s-manager 的扩展只读接口
//
// 这些接口补齐平台在「集群资源面板」里缺失的能力：
//   - /api/v1/k8s/services       Service 列表（含 NodePort / LB 地址）
//   - /api/v1/k8s/ingresses      Ingress 列表（含 host / path / TLS）
//   - /api/v1/k8s/configmaps     ConfigMap 列表（只给 key 名，不给内容，避免泄密）
//   - /api/v1/k8s/persistentvolumeclaims  PVC 列表（容量 / accessModes / 绑定状态）
//   - /api/v1/k8s/hpa            HPA 列表（当前/目标副本、指标）
//   - /api/v1/k8s/logs           Pod 日志（按 namespace/pod/container/tailLines）
//
// 全部只读，不写任何资源；仍受 WRITE_ENABLED 之外的服务端 RBAC 约束。
package main

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

func servicesHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ns := r.URL.Query().Get("namespace")
	path := "/api/v1/services"
	if ns != "" {
		path = "/api/v1/namespaces/" + url.PathEscape(ns) + "/services"
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				Namespace         string            `json:"namespace"`
				CreationTimestamp string            `json:"creationTimestamp"`
				Labels            map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Type      string `json:"type"`
				ClusterIP string `json:"clusterIP"`
				Ports     []struct {
					Name     string `json:"name"`
					Port     int    `json:"port"`
					Protocol string `json:"protocol"`
					NodePort int    `json:"nodePort,omitempty"`
				} `json:"ports"`
				Selector map[string]string `json:"selector"`
			} `json:"spec"`
			Status struct {
				LoadBalancer struct {
					Ingress []struct {
						IP       string `json:"ip"`
						Hostname string `json:"hostname"`
					} `json:"ingress"`
				} `json:"loadBalancer"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), path, &list); err != nil {
		writeAPIError(w, err)
		return
	}

	type portView struct {
		Name     string `json:"name,omitempty"`
		Port     int    `json:"port"`
		Protocol string `json:"protocol,omitempty"`
		NodePort int    `json:"nodePort,omitempty"`
	}
	type view struct {
		Name       string            `json:"name"`
		Namespace  string            `json:"namespace"`
		Type       string            `json:"type"`
		ClusterIP  string            `json:"clusterIp"`
		ExternalIP string            `json:"externalIp,omitempty"`
		Ports      []portView        `json:"ports"`
		Selector   map[string]string `json:"selector,omitempty"`
		Age        string            `json:"age"`
	}
	out := make([]view, 0, len(list.Items))
	for _, it := range list.Items {
		v := view{
			Name:      it.Metadata.Name,
			Namespace: it.Metadata.Namespace,
			Type:      it.Spec.Type,
			ClusterIP: it.Spec.ClusterIP,
			Selector:  it.Spec.Selector,
			Age:       humanAge(it.Metadata.CreationTimestamp),
		}
		for _, lb := range it.Status.LoadBalancer.Ingress {
			if lb.IP != "" {
				v.ExternalIP = lb.IP
			} else if lb.Hostname != "" {
				v.ExternalIP = lb.Hostname
			}
		}
		for _, p := range it.Spec.Ports {
			v.Ports = append(v.Ports, portView{Name: p.Name, Port: p.Port, Protocol: p.Protocol, NodePort: p.NodePort})
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	writeJSON(w, http.StatusOK, envelope{"total": len(out), "items": out, "services": out})
}

func ingressesHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ns := r.URL.Query().Get("namespace")
	path := "/apis/networking.k8s.io/v1/ingresses"
	if ns != "" {
		path = "/apis/networking.k8s.io/v1/namespaces/" + url.PathEscape(ns) + "/ingresses"
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				Namespace         string `json:"namespace"`
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Spec struct {
				IngressClassName string `json:"ingressClassName"`
				TLS              []struct {
					Hosts []string `json:"hosts"`
				} `json:"tls"`
				Rules []struct {
					Host string `json:"host"`
					HTTP struct {
						Paths []struct {
							Path     string `json:"path"`
							PathType string `json:"pathType"`
							Backend  struct {
								Service struct {
									Name string `json:"name"`
									Port struct {
										Number int    `json:"number"`
										Name   string `json:"name"`
									} `json:"port"`
								} `json:"service"`
							} `json:"backend"`
						} `json:"paths"`
					} `json:"http"`
				} `json:"rules"`
			} `json:"spec"`
			Status struct {
				LoadBalancer struct {
					Ingress []struct {
						IP string `json:"ip"`
					} `json:"ingress"`
				} `json:"loadBalancer"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), path, &list); err != nil {
		writeAPIError(w, err)
		return
	}

	type routeView struct {
		Host    string `json:"host,omitempty"`
		Path    string `json:"path,omitempty"`
		Service string `json:"service,omitempty"`
		Port    string `json:"port,omitempty"`
	}
	type view struct {
		Name      string      `json:"name"`
		Namespace string      `json:"namespace"`
		Class     string      `json:"class,omitempty"`
		TLS       bool        `json:"tls"`
		Address   string      `json:"address,omitempty"`
		Routes    []routeView `json:"routes"`
		Age       string      `json:"age"`
	}
	out := make([]view, 0, len(list.Items))
	for _, it := range list.Items {
		v := view{
			Name:      it.Metadata.Name,
			Namespace: it.Metadata.Namespace,
			Class:     it.Spec.IngressClassName,
			TLS:       len(it.Spec.TLS) > 0,
			Age:       humanAge(it.Metadata.CreationTimestamp),
		}
		for _, lb := range it.Status.LoadBalancer.Ingress {
			if lb.IP != "" {
				v.Address = lb.IP
			}
		}
		for _, rule := range it.Spec.Rules {
			for _, p := range rule.HTTP.Paths {
				rv := routeView{Host: rule.Host, Path: p.Path, Service: p.Backend.Service.Name}
				if p.Backend.Service.Port.Number > 0 {
					rv.Port = strconv.Itoa(p.Backend.Service.Port.Number)
				} else {
					rv.Port = p.Backend.Service.Port.Name
				}
				v.Routes = append(v.Routes, rv)
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	writeJSON(w, http.StatusOK, envelope{"total": len(out), "items": out, "ingresses": out})
}

// configmapsHandler 只返回 key 名与数量，绝不返回 value。
// 原因：ConfigMap 里偶尔会混进连接串/令牌，集群外围的只读面板不该成为泄露面。
func configmapsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ns := r.URL.Query().Get("namespace")
	path := "/api/v1/configmaps"
	if ns != "" {
		path = "/api/v1/namespaces/" + url.PathEscape(ns) + "/configmaps"
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				Namespace         string `json:"namespace"`
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Data map[string]string `json:"data"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), path, &list); err != nil {
		writeAPIError(w, err)
		return
	}
	type view struct {
		Name      string   `json:"name"`
		Namespace string   `json:"namespace"`
		KeyCount  int      `json:"keyCount"`
		Keys      []string `json:"keys"`
		Age       string   `json:"age"`
	}
	out := make([]view, 0, len(list.Items))
	for _, it := range list.Items {
		keys := make([]string, 0, len(it.Data))
		for key := range it.Data {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		out = append(out, view{
			Name: it.Metadata.Name, Namespace: it.Metadata.Namespace,
			KeyCount: len(keys), Keys: keys, Age: humanAge(it.Metadata.CreationTimestamp),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	writeJSON(w, http.StatusOK, envelope{"total": len(out), "items": out, "configmaps": out})
}

func pvcsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ns := r.URL.Query().Get("namespace")
	path := "/api/v1/persistentvolumeclaims"
	if ns != "" {
		path = "/api/v1/namespaces/" + url.PathEscape(ns) + "/persistentvolumeclaims"
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				Namespace         string `json:"namespace"`
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Spec struct {
				StorageClassName string   `json:"storageClassName"`
				AccessModes      []string `json:"accessModes"`
				VolumeName       string   `json:"volumeName"`
				Resources        struct {
					Requests map[string]string `json:"requests"`
				} `json:"resources"`
				VolumeMode string `json:"volumeMode"`
			} `json:"spec"`
			Status struct {
				Phase       string            `json:"phase"`
				AccessModes []string          `json:"accessModes"`
				Capacity    map[string]string `json:"capacity"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), path, &list); err != nil {
		writeAPIError(w, err)
		return
	}
	type view struct {
		Name         string   `json:"name"`
		Namespace    string   `json:"namespace"`
		Status       string   `json:"status"`
		Volume       string   `json:"volume,omitempty"`
		Capacity     string   `json:"capacity"`
		Requested    string   `json:"requested,omitempty"`
		AccessModes  []string `json:"accessModes"`
		StorageClass string   `json:"storageClass,omitempty"`
		VolumeMode   string   `json:"volumeMode,omitempty"`
		Age          string   `json:"age"`
	}
	out := make([]view, 0, len(list.Items))
	for _, it := range list.Items {
		cap := it.Status.Capacity["storage"]
		if cap == "" {
			cap = it.Spec.Resources.Requests["storage"]
		}
		access := it.Status.AccessModes
		if len(access) == 0 {
			access = it.Spec.AccessModes
		}
		out = append(out, view{
			Name: it.Metadata.Name, Namespace: it.Metadata.Namespace,
			Status: it.Status.Phase, Volume: it.Spec.VolumeName, Capacity: cap,
			Requested: it.Spec.Resources.Requests["storage"], AccessModes: access,
			StorageClass: it.Spec.StorageClassName, VolumeMode: it.Spec.VolumeMode,
			Age: humanAge(it.Metadata.CreationTimestamp),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	writeJSON(w, http.StatusOK, envelope{"total": len(out), "items": out, "pvcs": out})
}

func hpaHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ns := r.URL.Query().Get("namespace")
	path := "/apis/autoscaling/v2/horizontalpodautoscalers"
	if ns != "" {
		path = "/apis/autoscaling/v2/namespaces/" + url.PathEscape(ns) + "/horizontalpodautoscalers"
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				Namespace         string `json:"namespace"`
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Spec struct {
				MinReplicas *int32 `json:"minReplicas"`
				MaxReplicas int32  `json:"maxReplicas"`
				ScaleTarget struct {
					Kind string `json:"kind"`
					Name string `json:"name"`
				} `json:"scaleTargetRef"`
				Metrics []struct {
					Type     string `json:"type"`
					Resource *struct {
						Name   string `json:"name"`
						Target struct {
							Type               string `json:"type"`
							AverageUtilization *int32 `json:"averageUtilization"`
						} `json:"target"`
					} `json:"resource,omitempty"`
				} `json:"metrics"`
			} `json:"spec"`
			Status struct {
				CurrentReplicas int32 `json:"currentReplicas"`
				DesiredReplicas int32 `json:"desiredReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), path, &list); err != nil {
		writeAPIError(w, err)
		return
	}
	type metricView struct {
		Type        string `json:"type"`
		Resource    string `json:"resource,omitempty"`
		TargetType  string `json:"targetType,omitempty"`
		Utilization *int32 `json:"utilization,omitempty"`
	}
	type view struct {
		Name         string       `json:"name"`
		Namespace    string       `json:"namespace"`
		Target       string       `json:"target"`
		Min          int32        `json:"min"`
		Max          int32        `json:"max"`
		Current      int32        `json:"current"`
		Desired      int32        `json:"desired"`
		Metrics      []metricView `json:"metrics"`
		AtMax        bool         `json:"atMax"`
		Age          string       `json:"age"`
	}
	out := make([]view, 0, len(list.Items))
	for _, it := range list.Items {
		v := view{
			Name: it.Metadata.Name, Namespace: it.Metadata.Namespace,
			Target:  it.Spec.ScaleTarget.Kind + "/" + it.Spec.ScaleTarget.Name,
			Max:     it.Spec.MaxReplicas,
			Current: it.Status.CurrentReplicas,
			Desired: it.Status.DesiredReplicas,
			Age:     humanAge(it.Metadata.CreationTimestamp),
		}
		if it.Spec.MinReplicas != nil {
			v.Min = *it.Spec.MinReplicas
		}
		for _, m := range it.Spec.Metrics {
			mv := metricView{Type: m.Type}
			if m.Resource != nil {
				mv.Resource = m.Resource.Name
				mv.TargetType = m.Resource.Target.Type
				mv.Utilization = m.Resource.Target.AverageUtilization
			}
			v.Metrics = append(v.Metrics, mv)
		}
		v.AtMax = v.Desired >= v.Max && v.Max > 0
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	writeJSON(w, http.StatusOK, envelope{"total": len(out), "items": out, "hpas": out})
}

// podLogsHandler 直接把 kubelet 日志流透传成纯文本。
//
// 限制：
//   - tailLines 上限 5000，避免一次拉爆网关内存
//   - 只允许 GET；不落盘、不缓存，避免日志里的敏感信息被二次留存
func podLogsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	q := r.URL.Query()
	pod := strings.TrimSpace(q.Get("pod"))
	// 兼容 /api/v1/k8s/pods/<ns>/<pod>/logs 形式由 podDetailHandler 处理，
	// 这里只处理 ?namespace=&pod= 形式
	ns := strings.TrimSpace(q.Get("namespace"))
	if pod == "" || ns == "" {
		writeJSON(w, http.StatusBadRequest, envelope{
			"error":   "namespace_and_pod_required",
			"message": "用法：/api/v1/k8s/logs?namespace=default&pod=nginx&container=nginx&tailLines=200",
		})
		return
	}
	tail := 200
	if v := q.Get("tailLines"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 5000 {
			tail = n
		}
	}
	path := "/api/v1/namespaces/" + url.PathEscape(ns) + "/pods/" + url.PathEscape(pod) + "/log?tailLines=" + strconv.Itoa(tail)
	if c := strings.TrimSpace(q.Get("container")); c != "" {
		path += "&container=" + url.PathEscape(c)
	}
	if q.Get("previous") == "true" {
		path += "&previous=true"
	}
	if q.Get("timestamps") == "true" {
		path += "&timestamps=true"
	}

	code, body, err := k.doRaw(r.Context(), http.MethodGet, path)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, envelope{"error": "log_fetch_failed", "message": truncate(err.Error(), 400)})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Log-Pod", ns+"/"+pod)
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

// doRaw 拉原始字节（日志是 text/plain，不能按 JSON 解）。
func (k *kubeClient) doRaw(ctx context.Context, method, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, k.baseURL+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+k.token)
	// 注意：kube-apiserver 对 pods/log 只接受 `*/*`（或省略 Accept）。
	// 传 `text/plain` 会被 respondWithError 判成 406 NotAcceptable，
	// 所以这里绝不能写 text/plain。
	req.Header.Set("Accept", "*/*")
	resp, err := k.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return resp.StatusCode, body, nil
}
