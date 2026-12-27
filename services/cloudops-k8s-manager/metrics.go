// metrics.go —— 节点 / Pod 实时资源用量（metrics.k8s.io）
//
// 为什么单独一个文件：metrics-server 的 API 结构与 core v1 不一样
// （usage 是 quantity 字符串，没有 spec），混进 cluster_resources.go 会把
// 那里的 list/get 逻辑搅乱。这里只做「读 + 换算成百分比」。
//
// 换算规则（k8s quantity 语法的最小可用子集）：
//
//	CPU    "250m" = 0.25 核；"123456789n" = 0.123456789 核；"2" = 2 核
//	      统一换算成 millicore(int64)，避免浮点误差
//	内存   "Ki/Mi/Gi/Ti" 二进制、"K/M/G/T" 十进制、"123456" 裸字节
//	      统一换算成字节(int64)
//
// 只读，不做任何写操作。
package main

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// parseCPU 把 k8s CPU quantity 解析成 millicore。
// 无法解析时返回 0，调用方按 0 处理（宁可显示 0 也不要 500）。
func parseCPU(q string) int64 {
	s := strings.TrimSpace(q)
	if s == "" {
		return 0
	}
	switch {
	case strings.HasSuffix(s, "n"): // nanocore
		n, err := strconv.ParseInt(strings.TrimSuffix(s, "n"), 10, 64)
		if err != nil {
			return 0
		}
		return n / 1_000_000
	case strings.HasSuffix(s, "u"): // microcore
		n, err := strconv.ParseInt(strings.TrimSuffix(s, "u"), 10, 64)
		if err != nil {
			return 0
		}
		return n / 1_000
	case strings.HasSuffix(s, "m"): // millicore
		n, err := strconv.ParseInt(strings.TrimSuffix(s, "m"), 10, 64)
		if err != nil {
			return 0
		}
		return n
	default: // 纯核数，可能是小数（"0.5"）也可能是整数（"8"）
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0
		}
		return int64(f * 1000)
	}
}

// parseBytes 把 k8s 内存 quantity 解析成字节。
func parseBytes(q string) int64 {
	s := strings.TrimSpace(q)
	if s == "" {
		return 0
	}
	// 先试二进制后缀（长后缀优先，避免 "Ki" 被 "K" 先匹配）
	binary := map[string]int64{
		"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "Pi": 1 << 50,
	}
	for _, suf := range []string{"Pi", "Ti", "Gi", "Mi", "Ki"} {
		if strings.HasSuffix(s, suf) {
			n, err := strconv.ParseInt(strings.TrimSuffix(s, suf), 10, 64)
			if err != nil {
				return 0
			}
			return n * binary[suf]
		}
	}
	decimal := map[string]int64{
		"k": 1e3, "K": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15,
	}
	for _, suf := range []string{"P", "T", "G", "M", "K", "k"} {
		if strings.HasSuffix(s, suf) {
			n, err := strconv.ParseInt(strings.TrimSuffix(s, suf), 10, 64)
			if err != nil {
				return 0
			}
			return n * decimal[suf]
		}
	}
	// 裸字节，可能带小数
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int64(f)
}

// pct 返回 used/total 的百分比，保留一位小数；total 为 0 时返回 0。
func pct(used, total int64) float64 {
	if total <= 0 {
		return 0
	}
	v := float64(used) / float64(total) * 100
	// 保留一位小数，避免前端出现过长的浮点尾巴
	return float64(int64(v*10+0.5)) / 10
}

type nodeMetricsList struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Usage map[string]string `json:"usage"`
	} `json:"items"`
}

type podMetricsList struct {
	Items []struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Containers []struct {
			Name  string            `json:"name"`
			Usage map[string]string `json:"usage"`
		} `json:"containers"`
	} `json:"items"`
}

// nodesMetricsHandler：每个节点的 CPU / 内存用量与占比。
//
// 返回值里同时给出 allocatable，前端不必再查一次 /nodes。
// 若 metrics-server 不可用，返回 200 + available=false，
// 而不是 5xx —— 面板上「指标未就绪」比整页报错更有用。
func nodesMetricsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}

	var nl nodeList
	if err := k.get(r.Context(), "/api/v1/nodes", &nl); err != nil {
		writeAPIError(w, err)
		return
	}
	alloc := make(map[string][2]int64, len(nl.Items))
	for _, n := range nl.Items {
		alloc[n.Metadata.Name] = [2]int64{
			parseCPU(n.Status.Allocatable["cpu"]),
			parseBytes(n.Status.Allocatable["memory"]),
		}
	}

	var ml nodeMetricsList
	if err := k.get(r.Context(), "/apis/metrics.k8s.io/v1beta1/nodes", &ml); err != nil {
		writeJSON(w, http.StatusOK, envelope{
			"available": false,
			"reason":    truncate(err.Error(), 300),
			"hint":      "metrics-server 未就绪时该接口返回 available=false",
			"nodes":     []any{},
		})
		return
	}

	type view struct {
		Name           string  `json:"name"`
		CPUUsedMilli   int64   `json:"cpuUsedMilli"`
		CPUTotalMilli  int64   `json:"cpuTotalMilli"`
		CPUPercent     float64 `json:"cpuPercent"`
		MemUsedBytes   int64   `json:"memUsedBytes"`
		MemTotalBytes  int64   `json:"memTotalBytes"`
		MemPercent     float64 `json:"memPercent"`
		CPUUsedHuman   string  `json:"cpuUsedHuman"`
		MemUsedHuman   string  `json:"memUsedHuman"`
		MemTotalHuman  string  `json:"memTotalHuman"`
	}
	out := make([]view, 0, len(ml.Items))
	for _, it := range ml.Items {
		a := alloc[it.Metadata.Name]
		cpu := parseCPU(it.Usage["cpu"])
		mem := parseBytes(it.Usage["memory"])
		out = append(out, view{
			Name:          it.Metadata.Name,
			CPUUsedMilli:  cpu,
			CPUTotalMilli: a[0],
			CPUPercent:    pct(cpu, a[0]),
			MemUsedBytes:  mem,
			MemTotalBytes: a[1],
			MemPercent:    pct(mem, a[1]),
			CPUUsedHuman:  humanMilliCPU(cpu),
			MemUsedHuman:  humanBytes(mem),
			MemTotalHuman: humanBytes(a[1]),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	writeJSON(w, http.StatusOK, envelope{
		"available": true,
		"total":     len(out),
		"nodes":     out,
	})
}

// podsMetricsHandler：Pod 级用量，支持 namespace 过滤与「按用量倒排取前 N」。
//
// 参数：namespace（可选）、limit（默认 30，最大 200）、sort=cpu|memory
func podsMetricsHandler(k *kubeClient, w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	q := r.URL.Query()
	ns := strings.TrimSpace(q.Get("namespace"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	sortBy := strings.ToLower(strings.TrimSpace(q.Get("sort")))

	path := "/apis/metrics.k8s.io/v1beta1/pods"
	if ns != "" {
		path = "/apis/metrics.k8s.io/v1beta1/namespaces/" + url.PathEscape(ns) + "/pods"
	}
	var ml podMetricsList
	if err := k.get(r.Context(), path, &ml); err != nil {
		writeJSON(w, http.StatusOK, envelope{
			"available": false,
			"reason":    truncate(err.Error(), 300),
			"items":     []any{},
		})
		return
	}

	type view struct {
		Name          string `json:"name"`
		Namespace     string `json:"namespace"`
		CPUUsedMilli  int64  `json:"cpuUsedMilli"`
		MemUsedBytes  int64  `json:"memUsedBytes"`
		CPUUsedHuman  string `json:"cpuUsedHuman"`
		MemUsedHuman  string `json:"memUsedHuman"`
		Containers    int    `json:"containers"`
	}
	out := make([]view, 0, len(ml.Items))
	for _, it := range ml.Items {
		var cpu, mem int64
		for _, c := range it.Containers {
			cpu += parseCPU(c.Usage["cpu"])
			mem += parseBytes(c.Usage["memory"])
		}
		out = append(out, view{
			Name: it.Metadata.Name, Namespace: it.Metadata.Namespace,
			CPUUsedMilli: cpu, MemUsedBytes: mem,
			CPUUsedHuman: humanMilliCPU(cpu), MemUsedHuman: humanBytes(mem),
			Containers: len(it.Containers),
		})
	}
	switch sortBy {
	case "name":
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	case "memory":
		sort.Slice(out, func(i, j int) bool { return out[i].MemUsedBytes > out[j].MemUsedBytes })
	default: // cpu
		sort.Slice(out, func(i, j int) bool { return out[i].CPUUsedMilli > out[j].CPUUsedMilli })
	}
	total := len(out)
	if len(out) > limit {
		out = out[:limit]
	}
	writeJSON(w, http.StatusOK, envelope{
		"available": true,
		"namespace": ns,
		"total":     total,
		"returned":  len(out),
		"sort":      firstNonEmpty(sortBy, "cpu"),
		"items":     out,
	})
}

func humanMilliCPU(m int64) string {
	if m < 1000 {
		return strconv.FormatInt(m, 10) + "m"
	}
	return strconv.FormatFloat(float64(m)/1000, 'f', 2, 64)
}

func humanBytes(b int64) string {
	const (
		kib = 1 << 10
		mib = 1 << 20
		gib = 1 << 30
		tib = 1 << 40
	)
	switch {
	case b >= tib:
		return strconv.FormatFloat(float64(b)/tib, 'f', 2, 64) + "Ti"
	case b >= gib:
		return strconv.FormatFloat(float64(b)/gib, 'f', 2, 64) + "Gi"
	case b >= mib:
		return strconv.FormatFloat(float64(b)/mib, 'f', 0, 64) + "Mi"
	case b >= kib:
		return strconv.FormatFloat(float64(b)/kib, 'f', 0, 64) + "Ki"
	default:
		return strconv.FormatInt(b, 10) + "B"
	}
}
