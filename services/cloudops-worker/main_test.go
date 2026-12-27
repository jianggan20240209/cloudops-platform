package main

import "testing"

func TestParseCron_Valid(t *testing.T) {
	cases := []string{
		"* * * * *",
		"*/5 * * * *",
		"0 2 * * *",
		"0 0 1 * *",
		"30 4 * * 1-5",
		"0,15,30,45 * * * *",
		"5/10 * * * *",
		"0 0 * 1-12 0",
	}
	for _, spec := range cases {
		if _, err := parseCron(spec); err != nil {
			t.Errorf("parseCron(%q) unexpected error: %v", spec, err)
		}
	}
}

func TestParseCron_Invalid(t *testing.T) {
	cases := []string{
		"",
		"* * * *",        // 4 字段
		"* * * * * *",    // 6 字段
		"60 * * * *",     // 分钟越界
		"* 24 * * *",     // 小时越界
		"* * 0 * *",      // 日越界（最小 1）
		"* * * 13 *",     // 月越界
		"* * * * 7",      // 周越界（最大 6）
		"abc * * * *",    // 非数字
		"*/0 * * * *",    // step=0
		"5-3 * * * *",    // 区间反向
		",, * * * *",     // 空段
	}
	for _, spec := range cases {
		if _, err := parseCron(spec); err == nil {
			t.Errorf("parseCron(%q) should fail", spec)
		}
	}
}

func TestParseField_Steps(t *testing.T) {
	m, err := parseField("*/15", 0, 59)
	if err != nil {
		t.Fatalf("parseField: %v", err)
	}
	if len(m) != 4 { // 0,15,30,45
		t.Fatalf("expected 4 values, got %d: %v", len(m), m)
	}
	for _, want := range []int{0, 15, 30, 45} {
		if !m[want] {
			t.Errorf("missing %d", want)
		}
	}
}

func TestNextAfter_GeneratesFuture(t *testing.T) {
	// 每 5 分钟一次，下次触发应在 5 分钟内
	from := timeNow()
	next := nextAfter("*/5 * * * *", from)
	if !next.After(from) {
		t.Fatalf("next must be after now: from=%v next=%v", from, next)
	}
	if next.Sub(from) > 6*60*1e9 {
		t.Fatalf("next run too far: %v", next.Sub(from))
	}
	// 连续 5 次必须严格递增
	prev := from
	for i := 0; i < 5; i++ {
		n := nextAfter("*/5 * * * *", prev)
		if !n.After(prev) {
			t.Fatalf("iteration %d not advancing: prev=%v n=%v", i, prev, n)
		}
		prev = n
	}
}

func TestNextAfter_InvalidSpecDoesNotHang(t *testing.T) {
	// 无效表达式应返回 +24h，而不是死循环
	from := timeNow()
	next := nextAfter("bogus", from)
	if next.Sub(from) != 24*60*60*1e9 {
		t.Fatalf("invalid spec should fall back to +24h, got %v", next.Sub(from))
	}
}

func TestAddTask_TrimsHistory(t *testing.T) {
	w := &worker{tasks: map[string]*Task{}, order: nil}
	for i := 0; i < maxTasks+50; i++ {
		id := string(rune('a'+i%26)) + itoa(i)
		w.addTask(&Task{ID: id, Status: "succeeded"})
	}
	if len(w.order) > maxTasks {
		t.Fatalf("order should be trimmed to <= %d, got %d", maxTasks, len(w.order))
	}
	if len(w.tasks) > maxTasks {
		t.Fatalf("tasks should be trimmed to <= %d, got %d", maxTasks, len(w.tasks))
	}
}

func TestAddTask_KeepsRunning(t *testing.T) {
	// 正在运行的任务不能被裁剪掉
	w := &worker{tasks: map[string]*Task{}, order: nil}
	running := &Task{ID: "RUNNING", Status: "running"}
	w.addTask(running)
	for i := 0; i < maxTasks+10; i++ {
		w.addTask(&Task{ID: itoa(i), Status: "succeeded"})
	}
	if _, ok := w.tasks["RUNNING"]; !ok {
		t.Fatal("running task must not be trimmed")
	}
}

func TestKnownKinds(t *testing.T) {
	kinds := knownKinds()
	// 基础四类必须存在；后续迭代不断扩充，因此这里只校验下限与固定成员，
	// 具体总数由 tasks_extra_test.go 的 TestKnownKinds_ContainsNewKinds 负责。
	if len(kinds) < 4 {
		t.Fatalf("expected at least 4 kinds, got %d", len(kinds))
	}
	set := map[string]bool{}
	for _, k := range kinds {
		set[k] = true
	}
	for _, want := range []string{"http_call", "k8s_abnormal_scan", "notify", "noop"} {
		if !set[want] {
			t.Errorf("missing kind %q", want)
		}
	}
}
