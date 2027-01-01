package session

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// B22：agent_steps.result 有 4 条不是合法 UTF-8（PowerShell GBK 直接入库）。
// 入库前必须统一转码；转不动的要留标记，不许塞乱码。
func TestStepTextIsNormalizedToValidUTF8(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ses, err := st.GetCurrent("private", "", "1", "t")
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := st.BeginRun(ses.ID, "", "跑个命令")
	if err != nil {
		t.Fatal(err)
	}

	// "中文" 的 GBK 编码；直接入库会是非法的 UTF-8 序列。
	gbk := string([]byte{0xD6, 0xD0, 0xCE, 0xC4})
	step, _, err := st.BeginStep(run.ID, "gbk", "run_command", `{"command":"echo 1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateStep(step.ID, "succeeded", gbk); err != nil {
		t.Fatal(err)
	}
	steps, err := st.Steps(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 {
		t.Fatalf("步骤数不对: %d", len(steps))
	}
	if !utf8.ValidString(steps[0].Result) {
		t.Fatalf("结果仍不是合法 UTF-8: %q", steps[0].Result)
	}
	if steps[0].Result != "中文" {
		t.Fatalf("GBK 内容没有被正确转码: %q", steps[0].Result)
	}

	// 无法解码的字节：替换成占位符并留标记，而不是原样塞进库。
	bad := string([]byte{0xFF, 0xFE, 'a', 0x80})
	if err := st.UpdateStep(step.ID, "failed", bad); err != nil {
		t.Fatal(err)
	}
	steps, err = st.Steps(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(steps[0].Result) {
		t.Fatalf("非法字节被原样写入: %q", steps[0].Result)
	}
	if !strings.Contains(steps[0].Result, invalidTextMarker) {
		t.Fatalf("缺少转码失败标记: %q", steps[0].Result)
	}

	// 参数入口同样归一化（模型可能把 GBK 文本塞进参数）。
	step2, _, err := st.BeginStep(run.ID, "gbk-args", "run_command", gbk)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(step2.Args) || step2.Args != "中文" {
		t.Fatalf("参数未被归一化: %q", step2.Args)
	}

	// 已经是合法 UTF-8 的内容必须一字不改。
	if got := normalizeText("正常文本 skill risk task-9"); got != "正常文本 skill risk task-9" {
		t.Fatalf("误改正常文本: %q", got)
	}
}
