package main

import "testing"

// 这些测试锁定 isAbnormalPod 的判定语义。
// 背景：2026-12-28 曾把「重启次数 >= 5」当作异常，导致 208 个 Pod 里 145 个误报。
// 本实验室 Pod 普遍跑 100+ 天，Longhorn CSI / Cilium 累积几十次重启是常态。

func cs(ready bool, restarts int, waiting string) containerStatus {
	var s containerStatus
	s.Ready = ready
	s.RestartCount = restarts
	if waiting != "" {
		s.State.Waiting = &struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}{Reason: waiting}
	}
	return s
}

func podWith(phase string, statuses ...containerStatus) *pod {
	p := &pod{}
	p.Status.Phase = phase
	p.Status.ContainerStatuses = statuses
	return p
}

func TestIsAbnormal_RunningHealthy_NotAbnormal(t *testing.T) {
	p := podWith("Running", cs(true, 0, ""))
	v := podView{Ready: "1/1"}
	if isAbnormalPod(&v, p) {
		t.Fatal("healthy running pod must not be abnormal")
	}
}

func TestIsAbnormal_HighRestartsButHealthy_NotAbnormal_ButFlapping(t *testing.T) {
	// 这是实际踩过的坑：Longhorn CSI 跑 100 天重启 70 次，但当前 3/3 Running
	p := podWith("Running", cs(true, 70, ""), cs(true, 70, ""), cs(true, 70, ""))
	v := podView{Ready: "3/3", Restarts: 70}
	if isAbnormalPod(&v, p) {
		t.Fatal("healthy pod with high restart count must not be abnormal")
	}
	if !v.Flapping {
		t.Fatal("healthy pod with >=5 restarts should be marked flapping")
	}
}

func TestIsAbnormal_LowRestarts_NotFlapping(t *testing.T) {
	p := podWith("Running", cs(true, 2, ""))
	v := podView{Ready: "1/1", Restarts: 2}
	if isAbnormalPod(&v, p) {
		t.Fatal("must not be abnormal")
	}
	if v.Flapping {
		t.Fatal("restarts=2 must not be flapping")
	}
}

func TestIsAbnormal_CrashLoopBackOff(t *testing.T) {
	p := podWith("Running", cs(false, 12, "CrashLoopBackOff"))
	v := podView{Ready: "0/1", Restarts: 12}
	if !isAbnormalPod(&v, p) {
		t.Fatal("CrashLoopBackOff must be abnormal")
	}
}

func TestIsAbnormal_ImagePullBackOff(t *testing.T) {
	p := podWith("Pending", cs(false, 0, "ImagePullBackOff"))
	v := podView{Ready: "0/1"}
	if !isAbnormalPod(&v, p) {
		t.Fatal("ImagePullBackOff must be abnormal")
	}
}

func TestIsAbnormal_ContainerCreating_IsTransitional(t *testing.T) {
	// 刚创建的 Pod 处于 ContainerCreating，属于正常过渡，不该报异常
	p := podWith("Pending", cs(false, 0, "ContainerCreating"))
	v := podView{Ready: "0/1"}
	if isAbnormalPod(&v, p) {
		t.Fatal("ContainerCreating is transitional, must not be abnormal")
	}
}

func TestIsAbnormal_PodInitializing_IsTransitional(t *testing.T) {
	p := podWith("Pending", cs(false, 0, "PodInitializing"))
	v := podView{Ready: "0/1"}
	if isAbnormalPod(&v, p) {
		t.Fatal("PodInitializing is transitional, must not be abnormal")
	}
}

func TestIsAbnormal_Succeeded_NotAbnormal(t *testing.T) {
	// CronJob 完成后是 Succeeded，不算异常
	p := podWith("Succeeded", cs(false, 0, ""))
	v := podView{Ready: "0/1"}
	if isAbnormalPod(&v, p) {
		t.Fatal("Succeeded pod must not be abnormal")
	}
}

func TestIsAbnormal_Failed(t *testing.T) {
	p := podWith("Failed", cs(false, 1, ""))
	v := podView{Ready: "0/1"}
	if !isAbnormalPod(&v, p) {
		t.Fatal("Failed pod must be abnormal")
	}
}

func TestIsAbnormal_RunningButNotReady(t *testing.T) {
	p := podWith("Running", cs(false, 1, ""))
	v := podView{Ready: "0/1"}
	if !isAbnormalPod(&v, p) {
		t.Fatal("Running but not ready must be abnormal")
	}
}

func TestIsAbnormal_InitContainerBad(t *testing.T) {
	p := podWith("Pending")
	p.Status.InitContainerStatuses = []containerStatus{cs(false, 5, "CreateContainerConfigError")}
	v := podView{Ready: "0/0"}
	if !isAbnormalPod(&v, p) {
		t.Fatal("bad init container must be abnormal")
	}
}

