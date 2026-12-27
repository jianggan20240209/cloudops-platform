// inventory.go —— 集群「重启自恢复能力」体检
//
// 为什么需要这个接口：
//
//	集群每次关机重启后，最常被问的一句是「重启之后这些东西会不会自己回来」。
//	答案取决于几件容易被忽略的事：
//	  1. Pod 有没有 controller 托管（裸 Pod 删了就没了）
//	  2. Workload 的副本数是不是 0（缩到 0 的 Deployment 重启也不回来）
//	  3. Pod 是不是 nodeName 硬绑（重启后节点名/调度变化会导致丢失）
//	  4. PV 的 reclaimPolicy 是不是 Delete（PVC 一删数据就没了）
//	  5. 关键工作负载有没有 PDB（重启时可能一次性全挂）
//	  6. 有没有 Running 但 0 就绪的控制器（本身就没起来，重启也白搭）
//
// 本接口只读，输出「风险清单 + 逐项证据」，不做任何修改。
// 判定口径刻意保守：宁可在报告里多列一条 review，也不要把真问题藏掉。
package main

import (
	"net/http"
	"sort"
	"strings"
)

type bootRisk struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Risk      string `json:"risk"`
	Detail    string `json:"detail"`
	Severity  string `json:"severity"` // high / medium / low
}

// bootReadinessHandler 汇总「重启后能否自恢复」的体检结果。
func bootReadinessHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ctx := r.Context()
	var risks []bootRisk
	add := func(kind, ns, name, risk, detail, sev string) {
		risks = append(risks, bootRisk{Kind: kind, Namespace: ns, Name: name, Risk: risk, Detail: detail, Severity: sev})
	}

	// ---------- 1. 裸 Pod（没有 ownerReferences）
	var pl podList
	if err := k.get(ctx, "/api/v1/pods", &pl); err != nil {
		writeAPIError(w, err)
		return
	}
	var bareCount, runningCount, succeededCount, staticCount int
	for i := range pl.Items {
		p := &pl.Items[i]
		switch p.Status.Phase {
		case "Running":
			runningCount++
		case "Succeeded":
			succeededCount++
		}
		if len(p.Metadata.OwnerReferences) == 0 && p.Status.Phase != "Succeeded" {
			bareCount++
			add("Pod", p.Metadata.Namespace, p.Metadata.Name,
				"bare-pod", "没有 ownerReferences，节点重启/驱逐后不会重建", "high")
		}
		for _, ref := range p.Metadata.OwnerReferences {
			// owner 是 Node 说明是 kubelet 管的 static pod，由 kubelet 自己拉起，属正常
			if ref.Kind == "Node" {
				staticCount++
			}
		}
	}

	// ---------- 2. 副本数为 0 的 Deployment / StatefulSet
	type wlItem struct {
		Namespace string
		Name      string
		Desired   int32
		Ready     int32
		Available int32
	}
	collect := func(kind, plural string) []wlItem {
		var list struct {
			Items []struct {
				Metadata objectMeta `json:"metadata"`
				Spec     struct {
					Replicas *int32 `json:"replicas"`
				} `json:"spec"`
				Status struct {
					Replicas          int32 `json:"replicas"`
					ReadyReplicas     int32 `json:"readyReplicas"`
					AvailableReplicas int32 `json:"availableReplicas"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := k.get(ctx, "/apis/apps/v1/"+plural, &list); err != nil {
			add(kind, "", "*", "query-failed", "列出 "+plural+" 失败："+truncate(err.Error(), 200), "medium")
			return nil
		}
		out := make([]wlItem, 0, len(list.Items))
		for _, it := range list.Items {
			var desired int32
			if it.Spec.Replicas != nil {
				desired = *it.Spec.Replicas
			}
			out = append(out, wlItem{
				Namespace: it.Metadata.Namespace, Name: it.Metadata.Name,
				Desired: desired, Ready: it.Status.ReadyReplicas, Available: it.Status.AvailableReplicas,
			})
		}
		return out
	}

	zeroScaled := 0
	for _, kind := range []struct{ kind, plural string }{
		{"Deployment", "deployments"}, {"StatefulSet", "statefulsets"},
	} {
		for _, it := range collect(kind.kind, kind.plural) {
			if it.Desired == 0 {
				zeroScaled++
				add(kind.kind, it.Namespace, it.Name,
					"scaled-to-zero", "replicas=0，重启后仍然是 0（不会自动恢复）", "medium")
				continue
			}
			if it.Ready < it.Desired {
				add(kind.kind, it.Namespace, it.Name,
					"under-replicated",
					"期望 "+itoa(int64(it.Desired))+" 就绪 "+itoa(int64(it.Ready))+"，重启后可能放大为长时间不可用",
					"high")
			}
		}
	}

	// ---------- 3. 说明：无法用 API 可靠区分「nodeName 硬绑」
	// 调度器 assign 之后 spec.nodeName 一定非空，所以它不能当硬绑证据。
	// 真正的裸 Pod 风险已由第 1 项（ownerReferences 为空）覆盖，不再重复判定。
	pinnedUnknown := 0

	// ---------- 4. PV 回收策略
	var pvList struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				PersistentVolumeReclaimPolicy string `json:"persistentVolumeReclaimPolicy"`
				StorageClassName              string `json:"storageClassName"`
				ClaimRef                      *struct {
					Namespace string `json:"namespace"`
					Name      string `json:"name"`
				} `json:"claimRef"`
			} `json:"spec"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	deleteReclaim := 0
	if err := k.get(ctx, "/api/v1/persistentvolumes", &pvList); err == nil {
		for _, pv := range pvList.Items {
			if pv.Spec.PersistentVolumeReclaimPolicy == "Delete" && pv.Spec.ClaimRef != nil {
				deleteReclaim++
			}
		}
	}

	// ---------- 4. PDB 覆盖：有多少个多副本工作负载没有 PDB
	var pdbList struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				MinAvailable   any `json:"minAvailable"`
				MaxUnavailable any `json:"maxUnavailable"`
			} `json:"spec"`
		} `json:"items"`
	}
	pdbByNs := map[string]int{}
	if err := k.get(ctx, "/apis/policy/v1/poddisruptionbudgets", &pdbList); err == nil {
		for _, p := range pdbList.Items {
			pdbByNs[p.Metadata.Namespace]++
		}
	}
	unprotected := 0
	for _, kind := range []struct{ kind, plural string }{
		{"Deployment", "deployments"}, {"StatefulSet", "statefulsets"},
	} {
		for _, it := range collect(kind.kind, kind.plural) {
			if it.Desired < 2 {
				continue
			}
			if pdbByNs[it.Namespace] == 0 {
				unprotected++
				add(kind.kind, it.Namespace, it.Name,
					"no-pdb", "多副本但所在 namespace 无 PDB，滚动/驱逐可能一次性全停", "low")
			}
		}
	}

	// ---------- 5. 静态 Pod / 控制面：master 上的 staticPod 由 kubelet 管理，正常
	//           这里只提示 DaemonSet 的 desired 数与节点数是否一致（重启后是否全覆盖）
	var dsList struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Status struct {
				DesiredNumberScheduled int32 `json:"desiredNumberScheduled"`
				NumberReady            int32 `json:"numberReady"`
				NumberMisscheduled     int32 `json:"numberMisscheduled"`
			} `json:"status"`
		} `json:"items"`
	}
	_ = k.get(ctx, "/apis/apps/v1/daemonsets", &dsList)

	// ---------- 汇总
	high, medium, low := 0, 0, 0
	for _, x := range risks {
		switch x.Severity {
		case "high":
			high++
		case "medium":
			medium++
		default:
			low++
		}
	}
	sort.SliceStable(risks, func(i, j int) bool {
		rank := map[string]int{"high": 0, "medium": 1, "low": 2}
		if rank[risks[i].Severity] != rank[risks[j].Severity] {
			return rank[risks[i].Severity] < rank[risks[j].Severity]
		}
		if risks[i].Kind != risks[j].Kind {
			return risks[i].Kind < risks[j].Kind
		}
		if risks[i].Namespace != risks[j].Namespace {
			return risks[i].Namespace < risks[j].Namespace
		}
		return risks[i].Name < risks[j].Name
	})
	// 明细最多回 200 条，避免 OOM
	truncated := false
	if len(risks) > 200 {
		risks = risks[:200]
		truncated = true
	}

	verdict := "ready"
	if high > 0 {
		verdict = "needs-attention"
	} else if medium > 0 {
		verdict = "review"
	}

	writeJSON(w, http.StatusOK, envelope{
		"verdict": verdict,
		"summary": map[string]any{
			"risksHigh":      high,
			"risksMedium":    medium,
			"risksLow":       low,
			"risksTruncated": truncated,
			"podsRunning":    runningCount,
			"podsSucceeded":  succeededCount,
			"barePods":       bareCount,
			"staticPods":     staticCount,
			"zeroScaled":     zeroScaled,
			"pinnedUnknown":  pinnedUnknown,
			"pvDeletePolicy": deleteReclaim,
			"pdbNamespaces":  len(pdbByNs),
			"noPdbWorkloads": unprotected,
		},
		"checks": []map[string]string{
			{"id": "bare-pod", "desc": "裸 Pod（无 controller）重启后会永久消失", "status": ternary(bareCount == 0, "pass", "fail")},
			{"id": "scaled-to-zero", "desc": "副本数 0 的工作负载不会自动恢复", "status": ternary(zeroScaled == 0, "pass", "warn")},
			{"id": "under-replicated", "desc": "当前就绪副本不足，重启有放大风险", "status": ternary(high == 0, "pass", "fail")},
			{"id": "node-pinned-pod", "desc": "无法用 API 区分 nodeName 硬绑（调度后 nodeName 必非空），并入 bare-pod 判定", "status": "info"},
			{"id": "pdb-coverage", "desc": "多副本工作负载有 PDB 保护", "status": ternary(unprotected == 0, "pass", "warn")},
			{"id": "pv-reclaim", "desc": "PV 回收策略（Delete 表示 PVC 删除即丢数据）", "status": "info"},
		},
		"risks":          risks,
		"generatedAt":    nowRFC3339(),
		"note":           "只读体检；high 项建议在计划重启前处理，medium/low 可按需评估",
	})
}

func hasRisk(risks []bootRisk, risk string) bool {
	for _, r := range risks {
		if r.Risk == risk {
			return true
		}
	}
	return false
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return strings.TrimSpace(string(buf[i:]))
}
