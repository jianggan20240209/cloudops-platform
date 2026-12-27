// platform_insight.go —— 平台「功能是否真活着」的只读体检接口
//
// 为什么需要这一组：
//
//	前面已经有 pods / workloads / nodes 这类「资源存在性」接口，但运维最常问的问题
//	其实是「这个功能到底通不通」。资源存在 ≠ 功能可用：
//	  · Service 存在但 selector 匹配不到 Pod → 端点为空，访问 503
//	  · Argo Application 是 Synced，但 repo 拉不动 → 下次 refresh 就崩
//	  · Kyverno 策略全是 Enforce，但 policyreport 里堆着 fail → 准入随时拦业务
//	  · Longhorn 卷是 attached，但 robustness 不是 healthy → 数据随时丢
//
// 所以这里补 4 个接口，全部只读：
//   GET /api/v1/k8s/endpoints     Service 端点视图（谁有后端、谁空着）
//   GET /api/v1/k8s/storage       存储视图（Longhorn 卷健康 + PV/PVC 绑定 + 快照类）
//   GET /api/v1/k8s/policies      策略视图（Kyverno 策略 + 违规计数）
//   GET /api/v1/k8s/argocd/apps   Argo CD 应用同步/健康快照
//
// 权限不足时（RBAC 没给该组资源）返回 200 + available=false + reason，
// 而不是 500 —— 前端应当能区分「没权限」和「服务挂了」。
package main

import (
	"net/http"
	"sort"
	"strings"
)

// ---------------------------------------------------------------- endpoints

// endpointsHandler 报告每个 Service 的端点数量。
// 空的 endpoints 是「503 / connection refused」的直接原因，比看 Pod 状态更接近故障。
func endpointsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ns := r.URL.Query().Get("namespace")
	onlyEmpty := r.URL.Query().Get("onlyEmpty") == "true"

	svcPath := "/api/v1/services"
	epPath := "/api/v1/endpoints"
	if ns != "" {
		svcPath = "/api/v1/namespaces/" + ns + "/services"
		epPath = "/api/v1/namespaces/" + ns + "/endpoints"
	}

	var svcList struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				Type     string            `json:"type"`
				Selector map[string]string `json:"selector"`
				Ports    []struct {
					Name string `json:"name"`
					Port int    `json:"port"`
				} `json:"ports"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), svcPath, &svcList); err != nil {
		writeAPIError(w, err)
		return
	}

	var epList struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Subsets []struct {
				Addresses []struct {
					IP       string `json:"ip"`
					NodeName string `json:"nodeName"`
					TargetRef struct {
						Kind string `json:"kind"`
						Name string `json:"name"`
					} `json:"targetRef"`
				} `json:"addresses"`
				NotReadyAddresses []struct {
					IP string `json:"ip"`
				} `json:"notReadyAddresses"`
				Ports []struct {
					Name string `json:"name"`
					Port int    `json:"port"`
				} `json:"ports"`
			} `json:"subsets"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), epPath, &epList); err != nil {
		writeAPIError(w, err)
		return
	}

	type epKey struct{ ns, name string }
	ready := map[epKey]int{}
	notReady := map[epKey]int{}
	nodes := map[epKey]map[string]struct{}{}
	for _, it := range epList.Items {
		key := epKey{it.Metadata.Namespace, it.Metadata.Name}
		if nodes[key] == nil {
			nodes[key] = map[string]struct{}{}
		}
		for _, s := range it.Subsets {
			ready[key] += len(s.Addresses)
			notReady[key] += len(s.NotReadyAddresses)
			for _, a := range s.Addresses {
				if a.NodeName != "" {
					nodes[key][a.NodeName] = struct{}{}
				}
			}
		}
	}

	type view struct {
		Namespace    string `json:"namespace"`
		Name         string `json:"name"`
		Type         string `json:"type"`
		Ready        int    `json:"ready"`
		NotReady     int    `json:"notReady"`
		SpreadNodes  int    `json:"spreadNodes"`
		HasSelector  bool   `json:"hasSelector"`
		Status       string `json:"status"` // ok / degraded / empty / external
		StatusReason string `json:"statusReason,omitempty"`
	}
	out := make([]view, 0, len(svcList.Items))
	emptyCount, degradedCount, reservedCount := 0, 0, 0
	for _, it := range svcList.Items {
		key := epKey{it.Metadata.Namespace, it.Metadata.Name}
		v := view{
			Namespace:   it.Metadata.Namespace,
			Name:        it.Metadata.Name,
			Type:        it.Spec.Type,
			Ready:       ready[key],
			NotReady:    notReady[key],
			SpreadNodes: len(nodes[key]),
			HasSelector: len(it.Spec.Selector) > 0,
		}
		v.Status, v.StatusReason = classifyEndpoint(it.Spec.Type, v.HasSelector, v.Ready, v.NotReady)
		// 结构上就该空的（控制面 host 进程、Longhorn RWX 代理）改判 reserved，
		// 否则每天稳定 7 条假警报，工具会失去可信度。
		if v.Status == "empty" {
			if reason := endpointExemptionFor(v.Namespace, v.Name); reason != "" {
				v.Status, v.StatusReason = "reserved", reason
			}
		}
		switch v.Status {
		case "empty":
			emptyCount++
		case "degraded":
			degradedCount++
		case "reserved":
			reservedCount++
		}
		out = append(out, v)
	}

	if onlyEmpty {
		filtered := make([]view, 0, emptyCount)
		for _, v := range out {
			if v.Status == "empty" || v.Status == "degraded" {
				filtered = append(filtered, v)
			}
		}
		out = filtered
	}

	sort.Slice(out, func(i, j int) bool {
		rank := func(s string) int {
			switch s {
			case "empty":
				return 0
			case "degraded":
				return 1
			case "ok":
				return 2
			default: // external / reserved 排最后
				return 3
			}
		}
		if rank(out[i].Status) != rank(out[j].Status) {
			return rank(out[i].Status) < rank(out[j].Status)
		}
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})

	writeJSON(w, http.StatusOK, envelope{
		"total":     len(out),
		"empty":     emptyCount,
		"degraded":  degradedCount,
		"reserved":  reservedCount,
		"items":     out,
		"generated": nowRFC3339(),
		"note":      "ready=0 且 selector 非空 → 该 Service 现在访问一定失败；reserved 为结构上就该空的豁免项",
	})
}

// ---------------------------------------------------------------- storage

// storageHandler 汇总存储健康：Longhorn 卷 robustness、PVC/PV 绑定、VolumeSnapshotClass。
// Longhorn CRD 不存在时自动降级，不影响其它部分。
func storageHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ctx := r.Context()

	// ---- PVC
	var pvcList struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				Namespace         string `json:"namespace"`
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Spec struct {
				StorageClassName string   `json:"storageClassName"`
				AccessModes      []string `json:"accessModes"`
				Resources        struct {
					Requests map[string]string `json:"requests"`
				} `json:"resources"`
				VolumeName string `json:"volumeName"`
			} `json:"spec"`
			Status struct {
				Phase    string            `json:"phase"`
				Capacity map[string]string `json:"capacity"`
			} `json:"status"`
		} `json:"items"`
	}
	pvcOK := true
	if err := k.get(ctx, "/api/v1/persistentvolumeclaims", &pvcList); err != nil {
		pvcOK = false
		pvcList.Items = nil
	}

	// ---- PV reclaim policy
	var pvList struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				PersistentVolumeReclaimPolicy string `json:"persistentVolumeReclaimPolicy"`
				StorageClassName              string `json:"storageClassName"`
			} `json:"spec"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	pvOK := true
	if err := k.get(ctx, "/api/v1/persistentvolumes", &pvList); err != nil {
		pvOK = false
	}
	reclaimByClass := map[string]string{}
	for _, pv := range pvList.Items {
		if pv.Spec.StorageClassName != "" {
			reclaimByClass[pv.Spec.StorageClassName] = pv.Spec.PersistentVolumeReclaimPolicy
		}
	}

	// ---- Longhorn volumes（可能不存在）
	var lhList struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Size         string `json:"size"`
				Replicas     int    `json:"numberOfReplicas"`
				AccessMode   string `json:"accessMode"`
				DataLocality string `json:"dataLocality"`
			} `json:"spec"`
			Status struct {
				State        string `json:"state"`
				Robustness   string `json:"robustness"`
				ActualSize   int64  `json:"actualSize"`
				CurrentNode  string `json:"currentNodeID"`
				KubernetesSt struct {
					PVName  string `json:"pvName"`
					PVCName string `json:"pvcName"`
				} `json:"kubernetesStatus"`
			} `json:"status"`
		} `json:"items"`
	}
	lhAvailable := true
	lhErr := ""
	if err := k.get(ctx, "/apis/longhorn.io/v1beta2/volumes", &lhList); err != nil {
		lhAvailable = false
		lhErr = truncate(err.Error(), 200)
	}

	type lhView struct {
		Name        string `json:"name"`
		PVC         string `json:"pvc,omitempty"`
		State       string `json:"state"`
		Robustness  string `json:"robustness"`
		SpecSize    string `json:"specSize"`
		ActualBytes int64  `json:"actualBytes"`
		Replicas    int    `json:"replicas"`
		Node        string `json:"node,omitempty"`
		Healthy     bool   `json:"healthy"`
	}
	lhOut := make([]lhView, 0, len(lhList.Items))
	unhealthy := 0
	for _, it := range lhList.Items {
		healthy := it.Status.Robustness == "healthy" && it.Status.State == "attached"
		if it.Status.State == "detached" && it.Status.Robustness == "unknown" {
			// 未挂载的卷在 Longhorn 里 robustness=unknown 是正常状态（用完就卸）
			healthy = true
		}
		if !healthy {
			unhealthy++
		}
		lhOut = append(lhOut, lhView{
			Name:        it.Metadata.Name,
			PVC:         it.Status.KubernetesSt.PVCName,
			State:       it.Status.State,
			Robustness:  it.Status.Robustness,
			SpecSize:    it.Spec.Size,
			ActualBytes: it.Status.ActualSize,
			Replicas:    it.Spec.Replicas,
			Node:        it.Status.CurrentNode,
			Healthy:     healthy,
		})
	}
	sort.Slice(lhOut, func(i, j int) bool {
		if lhOut[i].Healthy != lhOut[j].Healthy {
			return !lhOut[i].Healthy
		}
		return lhOut[i].Name < lhOut[j].Name
	})

	// ---- VolumeSnapshotClass
	var vscList struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Driver string `json:"driver"`
		} `json:"items"`
	}
	vscCount := 0
	if err := k.get(ctx, "/apis/snapshot.storage.k8s.io/v1/volumesnapshotclasses", &vscList); err == nil {
		vscCount = len(vscList.Items)
	}

	// ---- PVC 汇总
	type classStat struct {
		Class   string `json:"class"`
		Count   int    `json:"count"`
		Bound   int    `json:"bound"`
		Reclaim string `json:"reclaim,omitempty"`
	}
	byClass := map[string]*classStat{}
	totalBytes := int64(0)
	_ = totalBytes
	pending := 0
	for _, p := range pvcList.Items {
		cls := p.Spec.StorageClassName
		if cls == "" {
			cls = "(default)"
		}
		st := byClass[cls]
		if st == nil {
			st = &classStat{Class: cls, Reclaim: reclaimByClass[p.Spec.StorageClassName]}
			byClass[cls] = st
		}
		st.Count++
		if p.Status.Phase == "Bound" {
			st.Bound++
		} else {
			pending++
		}
	}
	classes := make([]*classStat, 0, len(byClass))
	for _, st := range byClass {
		classes = append(classes, st)
	}
	sort.Slice(classes, func(i, j int) bool { return classes[i].Count > classes[j].Count })

	writeJSON(w, http.StatusOK, envelope{
		"pvc": map[string]any{
			"available": pvcOK,
			"total":     len(pvcList.Items),
			"pending":   pending,
			"byClass":   classes,
		},
		"pv": map[string]any{
			"available": pvOK,
			"total":     len(pvList.Items),
		},
		"longhorn": map[string]any{
			"available": lhAvailable,
			"reason":    lhErr,
			"total":     len(lhOut),
			"unhealthy": unhealthy,
			"volumes":   lhOut,
		},
		"volumeSnapshotClasses": vscCount,
		"generated":             nowRFC3339(),
	})
}

// ---------------------------------------------------------------- policies

// policiesHandler 把 Kyverno 策略与 policyreport 的违规计数合起来。
// 「全 Enforce 且 0 违规」才是可以放心准入的状态；有违规还 Enforce 说明下个 Pod 就会被拦。
func policiesHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ctx := r.Context()

	var cpList struct {
		Items []struct {
			Metadata struct {
				Name              string `json:"name"`
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Spec struct {
				ValidationFailureAction string   `json:"validationFailureAction"`
				Rules                   []struct{ Name string `json:"name"` } `json:"rules"`
			} `json:"spec"`
		} `json:"items"`
	}
	cpAvailable := true
	cpErr := ""
	if err := k.get(ctx, "/apis/kyverno.io/v1/clusterpolicies", &cpList); err != nil {
		cpAvailable = false
		cpErr = truncate(err.Error(), 200)
	}

	// policyreport 是 wgpolicyk8s.io/v1alpha2
	var prList struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Summary struct {
				Pass  int `json:"pass"`
				Fail  int `json:"fail"`
				Warn  int `json:"warn"`
				Error int `json:"error"`
				Skip  int `json:"skip"`
			} `json:"summary"`
			Results []struct {
				Policy string `json:"policy"`
				Rule   string `json:"rule"`
				Result string `json:"result"`
				// Kyverno 1.10+ 用 policy（ClusterPolicy 名），旧版用 policy
				Message string `json:"message"`
			} `json:"results"`
		} `json:"items"`
	}
	prAvailable := true
	prErr := ""
	if err := k.get(ctx, "/apis/wgpolicyk8s.io/v1alpha2/clusterpolicyreports", &prList); err != nil {
		// 退一步试 namespaced 的 policyreports
		if err2 := k.get(ctx, "/apis/wgpolicyk8s.io/v1alpha2/policyreports", &prList); err2 != nil {
			prAvailable = false
			prErr = truncate(err.Error()+" / "+err2.Error(), 240)
		}
	}

	failByPolicy := map[string]int{}
	totalFail, totalPass, totalSkip := 0, 0, 0
	for _, rep := range prList.Items {
		totalFail += rep.Summary.Fail
		totalPass += rep.Summary.Pass
		totalSkip += rep.Summary.Skip
		for _, res := range rep.Results {
			if strings.EqualFold(res.Result, "fail") {
				failByPolicy[res.Policy]++
			}
		}
	}

	type polView struct {
		Name    string `json:"name"`
		Action  string `json:"action"`
		Rules   int    `json:"rules"`
		Fails   int    `json:"fails"`
		Age     string `json:"age"`
		Verdict string `json:"verdict"` // ok / watch / blocking-risk
	}
	pols := make([]polView, 0, len(cpList.Items))
	blockingRisk := 0
	for _, cp := range cpList.Items {
		v := polView{
			Name:   cp.Metadata.Name,
			Action: cp.Spec.ValidationFailureAction,
			Rules:  len(cp.Spec.Rules),
			Fails:  failByPolicy[cp.Metadata.Name],
			Age:    humanAge(cp.Metadata.CreationTimestamp),
		}
		switch {
		case v.Action == "Enforce" && v.Fails > 0:
			v.Verdict = "blocking-risk"
			blockingRisk++
		default:
			v.Verdict = policyVerdict(v.Action, v.Fails)
		}
		pols = append(pols, v)
	}
	sort.Slice(pols, func(i, j int) bool {
		if pols[i].Fails != pols[j].Fails {
			return pols[i].Fails > pols[j].Fails
		}
		return pols[i].Name < pols[j].Name
	})

	verdict := "ok"
	switch {
	case blockingRisk > 0:
		verdict = "blocking-risk"
	case totalFail > 0:
		verdict = "watch"
	case !cpAvailable:
		verdict = "unknown"
	}

	writeJSON(w, http.StatusOK, envelope{
		"verdict": verdict,
		"clusterPolicies": map[string]any{
			"available": cpAvailable,
			"reason":    cpErr,
			"total":     len(pols),
			"items":     pols,
		},
		"reports": map[string]any{
			"available": prAvailable,
			"reason":    prErr,
			"pass":      totalPass,
			"fail":      totalFail,
			"skip":      totalSkip,
			"failByPolicy": failByPolicy,
		},
		"blockingRisk": blockingRisk,
		"generated":    nowRFC3339(),
		"note":         "Enforce 且有 fail = 下一个不合规 Pod 会被拒绝创建",
	})
}

// ---------------------------------------------------------------- argocd

// argocdAppsHandler 返回 Argo CD Application 的同步/健康快照。
// 只读；权限不足时返回 available=false，前端据此提示「未授权」而不是报错。
func argocdAppsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string            `json:"name"`
				Namespace         string            `json:"namespace"`
				CreationTimestamp string            `json:"creationTimestamp"`
				Annotations       map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				Project string `json:"project"`
				Source  struct {
					RepoURL        string `json:"repoURL"`
					Path           string `json:"path"`
					TargetRevision string `json:"targetRevision"`
				} `json:"source"`
				Destination struct {
					Namespace string `json:"namespace"`
					Server    string `json:"server"`
				} `json:"destination"`
			} `json:"spec"`
			Status struct {
				Sync struct {
					Status   string `json:"status"`
					Revision string `json:"revision"`
				} `json:"sync"`
				Health struct {
					Status  string `json:"status"`
					Message string `json:"message"`
				} `json:"health"`
				OperationState struct {
					Phase   string `json:"phase"`
					Message string `json:"message"`
					// 起止时间，前端用它算「上次同步多久前」
					StartedAt  string `json:"startedAt"`
					FinishedAt string `json:"finishedAt"`
				} `json:"operationState"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := k.get(r.Context(), "/apis/argoproj.io/v1alpha1/applications", &list); err != nil {
		writeJSON(w, http.StatusOK, envelope{
			"available": false,
			"reason":    truncate(err.Error(), 240),
			"items":     []any{},
			"generated": nowRFC3339(),
			"note":      "读不到 applications.argoproj.io —— 检查 ClusterRole 是否包含该组",
		})
		return
	}

	type appView struct {
		Name          string `json:"name"`
		Project       string `json:"project"`
		RepoURL       string `json:"repoUrl"`
		Path          string `json:"path"`
		TargetRev     string `json:"targetRevision"`
		DestNamespace string `json:"destNamespace"`
		Sync          string `json:"sync"`
		Health        string `json:"health"`
		HealthMessage string `json:"healthMessage,omitempty"`
		Revision      string `json:"revision,omitempty"`
		LastOperation string `json:"lastOperation,omitempty"`
		OpMessage     string `json:"opMessage,omitempty"`
		FinishedAt    string `json:"finishedAt,omitempty"`
		Age           string `json:"age"`
	}
	out := make([]appView, 0, len(list.Items))
	drift, degraded, unknown := 0, 0, 0
	for _, a := range list.Items {
		v := appView{
			Name:          a.Metadata.Name,
			Project:       a.Spec.Project,
			RepoURL:       a.Spec.Source.RepoURL,
			Path:          a.Spec.Source.Path,
			TargetRev:     a.Spec.Source.TargetRevision,
			DestNamespace: a.Spec.Destination.Namespace,
			Sync:          a.Status.Sync.Status,
			Health:        a.Status.Health.Status,
			HealthMessage: a.Status.Health.Message,
			Revision:      shortRev(a.Status.Sync.Revision),
			LastOperation: a.Status.OperationState.Phase,
			OpMessage:     a.Status.OperationState.Message,
			FinishedAt:    a.Status.OperationState.FinishedAt,
			Age:           humanAge(a.Metadata.CreationTimestamp),
		}
		switch v.Health {
		case "Degraded":
			degraded++
		case "Unknown", "":
			unknown++
		}
		if v.Sync != "Synced" && v.Sync != "" {
			drift++
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		rank := func(v appView) int {
			switch {
			case v.Health == "Degraded":
				return 0
			case v.Sync != "Synced":
				return 1
			case v.Health != "Healthy":
				return 2
			default:
				return 3
			}
		}
		if rank(out[i]) != rank(out[j]) {
			return rank(out[i]) < rank(out[j])
		}
		return out[i].Name < out[j].Name
	})

	verdict := argoOverallVerdict(degraded, drift, unknown)

	writeJSON(w, http.StatusOK, envelope{
		"available": true,
		"total":     len(out),
		"drift":     drift,
		"degraded":  degraded,
		"unknown":   unknown,
		"verdict":   verdict,
		"items":     out,
		"generated": nowRFC3339(),
	})
}

// classifyEndpoint 是端点状态机。/api/v1/k8s/endpoints 与单元测试共用同一份判定，
// 避免「测试里一套逻辑、线上另一套逻辑」的经典漂移。
//
//	ok        有 ready 端点，且没有未就绪端点
//	degraded  有 ready 端点，但还有 notReady（滚动/重启中）
//	empty     selector 在但一个 ready 都没有 → 访问必然 503（最需要关注）
//	external  无 selector 或 ExternalName，端点不由 controller 维护
//	reserved  结构上就该是空的（见 endpointExemptions），不算故障
func classifyEndpoint(svcType string, hasSelector bool, ready, notReady int) (string, string) {
	switch {
	case svcType == "ExternalName":
		return "external", "ExternalName 不做端点探测"
	case ready == 0 && hasSelector:
		return "empty", "selector 存在但没有任何 ready 端点，访问会 503"
	case ready == 0 && !hasSelector:
		return "external", "无 selector，端点由手工 Endpoints 或外部维护"
	case notReady > 0:
		return "degraded", "部分端点未就绪"
	default:
		return "ok", ""
	}
}

// endpointExemption 描述「结构上就该空着」的 Service。
//
// 为什么需要这张表：不带豁免时本集群会稳定报 7 条 empty，全是假警报 ——
//   · kube-prometheus-stack-kube-{controller-manager,scheduler,etcd,proxy}
//     是 kube-prometheus-stack 默认给「host 进程形态的控制面」建的 Service。
//     这几个组件在本集群是 systemd 进程而不是 Pod，selector 永远匹配不到；
//     真正抓 etcd 指标走的是手工 Endpoints 的 kube-etcd-host（E-12）。
//   · longhorn-system/pvc-* 是 Longhorn 给 RWX 卷自动建的 share-manager 代理
//     Service，只有该卷被 RWX 挂载时才有端点，平时为空是正常的。
//
// 假警报比不报警更有害：每天都报 7 条，人就再也不看了。
// 所以这些归入 reserved，单独计数，不混进 empty。
type endpointExemption struct {
	Namespaces []string   // 空表示不限 namespace
	NamePrefix []string   // 名字前缀
	ExactNames []string   // 精确名字
	Reason     string
}

var endpointExemptions = []endpointExemption{
	{
		Namespaces: []string{"kube-system"},
		ExactNames: []string{
			"kube-prometheus-stack-kube-controller-manager",
			"kube-prometheus-stack-kube-scheduler",
			"kube-prometheus-stack-kube-proxy",
			"kube-prometheus-stack-kube-etcd",
			"kube-prometheus-stack-kube-etcd-client",
		},
		Reason: "控制面为 systemd 进程而非 Pod，selector 永远匹配不到；etcd 指标走 kube-etcd-host（E-12）",
	},
	{
		Namespaces: []string{"longhorn-system"},
		NamePrefix: []string{"pvc-"},
		Reason:     "Longhorn RWX share-manager 代理 Service，仅卷被 RWX 挂载时才有端点",
	},
}

// endpointExemptionFor 返回匹配的豁免理由；无匹配返回空串。
func endpointExemptionFor(namespace, name string) string {
	for _, ex := range endpointExemptions {
		if len(ex.Namespaces) > 0 {
			matched := false
			for _, ns := range ex.Namespaces {
				if ns == namespace {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		for _, exact := range ex.ExactNames {
			if exact == name {
				return ex.Reason
			}
		}
		for _, prefix := range ex.NamePrefix {
			if strings.HasPrefix(name, prefix) {
				return ex.Reason
			}
		}
	}
	return ""
}

// policyVerdict 判定单条 Kyverno 策略的风险级别。
// Enforce + fail 是唯一会直接拦停发布的状态，因此单独一级。
func policyVerdict(action string, fails int) string {
	switch {
	case action == "Enforce" && fails > 0:
		return "blocking-risk"
	case fails > 0:
		return "watch"
	default:
		return "ok"
	}
}

// argoOverallVerdict 汇总 Argo 应用整体结论。Degraded 优先级最高。
func argoOverallVerdict(degraded, drift, unknown int) string {
	switch {
	case degraded > 0:
		return "degraded"
	case drift > 0 || unknown > 0:
		return "review"
	default:
		return "healthy"
	}
}

// shortRev 把 40 位 commit 截短，前端表格里更好读。
func shortRev(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}
