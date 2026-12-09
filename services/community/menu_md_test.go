package community

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"gobot/adapter"
	"gobot/core"
)

var menuFooterRE = regexp.MustCompile(`第 (\d+)/(\d+) 页`)

func menuPageOf(t *testing.T, text string) (int, int) {
	t.Helper()
	m := menuFooterRE.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("菜单缺少页码: %q", text)
	}
	var page, total int
	fmt.Sscanf(m[1], "%d", &page)
	fmt.Sscanf(m[2], "%d", &total)
	return page, total
}

func menuSend(t *testing.T, s *Service, m *mock, ev *core.Event, text string) string {
	t.Helper()
	drain(m)
	if !s.menu(ev, text) {
		t.Fatalf("菜单指令 %q 未被处理", text)
	}
	return textOf(next(t, m))
}

func bulletLines(md string) []string {
	var out []string
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(line, "- ") {
			out = append(out, strings.TrimPrefix(line, "- "))
		}
	}
	return out
}

// 降级后列表符号会变成 "· "。按行首统计, 避免把标题里的 " · " 算进去。
func plainBulletLines(plain string) []string {
	var out []string
	for _, line := range strings.Split(plain, "\n") {
		if strings.HasPrefix(line, "· ") {
			out = append(out, strings.TrimPrefix(line, "· "))
		}
	}
	return out
}

// 群娱菜单必须真的用 md 结构: # 标题 / **分组** / - 列表 / > 引用。
func TestMenuUsesMarkdownStructure(t *testing.T) {
	s, m := testService(t)
	ev := event("1", "10", "菜单")
	text := menuSend(t, s, m, ev, "菜单")

	if !strings.HasPrefix(text, "# 罐头喵 · 功能菜单\n") {
		t.Fatalf("标题不是一级标题: %q", text)
	}
	for _, want := range []string{"\n**娱乐**\n", "\n- 签到 / 查询\n", "\n> 娱乐数据范围：", "\n> 第 1/"} {
		if !strings.Contains(text, want) {
			t.Fatalf("菜单缺少 md 结构 %q:\n%s", want, text)
		}
	}
	if !strings.Contains(text, "回复「下一页」") {
		t.Fatalf("多页菜单缺少可手输的翻页提示:\n%s", text)
	}
	if got := len(bulletLines(text)); got != menuPageSize {
		t.Fatalf("第一页条目数 = %d, want %d", got, menuPageSize)
	}
}

// 翻页全部走纯文本指令: 下一页 / 上一页 / 菜单 N / 第N页。
func TestMenuPagingByTypedText(t *testing.T) {
	s, m := testService(t)
	ev := event("1", "10", "菜单")
	first := menuSend(t, s, m, ev, "菜单")
	page1, total := menuPageOf(t, first)
	if page1 != 1 || total < 2 {
		t.Fatalf("测试前提不成立: page=%d total=%d", page1, total)
	}

	second := menuSend(t, s, m, ev, "下一页")
	if page, _ := menuPageOf(t, second); page != 2 {
		t.Fatalf("「下一页」没有到第 2 页: %q", second)
	}
	if second == first {
		t.Fatal("第 2 页与第 1 页内容相同")
	}

	back := menuSend(t, s, m, ev, "上一页")
	if page, _ := menuPageOf(t, back); page != 1 || back != first {
		t.Fatalf("「上一页」没有回到第 1 页: page=%d\n%s", page, back)
	}

	jump := menuSend(t, s, m, ev, fmt.Sprintf("菜单 %d", total))
	if page, _ := menuPageOf(t, jump); page != total {
		t.Fatalf("「菜单 %d」没有到最后一页: %q", total, jump)
	}

	clamped := menuSend(t, s, m, ev, "下一页")
	if page, _ := menuPageOf(t, clamped); page != total {
		t.Fatalf("最后一页继续「下一页」应停在末页, got %d", page)
	}

	zero := menuSend(t, s, m, ev, "菜单 0")
	if page, _ := menuPageOf(t, zero); page != 1 {
		t.Fatalf("页码 0 应回到第 1 页, got %d", page)
	}

	byPage := menuSend(t, s, m, ev, "第2页")
	if page, _ := menuPageOf(t, byPage); page != 2 {
		t.Fatalf("「第2页」没有生效: %q", byPage)
	}
}

// 只有一页时不再提示「下一页」, 页码固定 1/1。
func TestMenuSinglePageHasNoNextHint(t *testing.T) {
	s, m := testService(t)
	text := menuSend(t, s, m, event("2", "10", "娱乐功能"), "娱乐功能")
	if page, total := menuPageOf(t, text); page != 1 || total != 1 {
		t.Fatalf("娱乐菜单应只有一页, got %d/%d", page, total)
	}
	if strings.Contains(text, "回复「下一页」") {
		t.Fatalf("单页菜单不应提示下一页:\n%s", text)
	}
}

// 降级只许少样式, 不许少条目: 用 B8 现有的 adapter.PlainText 走真实降级函数。
func TestMenuDowngradeKeepsEveryItem(t *testing.T) {
	s, m := testService(t)
	ev := event("1", "10", "菜单")
	first := menuSend(t, s, m, ev, "菜单")
	_, total := menuPageOf(t, first)

	mdPages := []string{first}
	for page := 2; page <= total; page++ {
		mdPages = append(mdPages, menuSend(t, s, m, ev, fmt.Sprintf("菜单 %d", page)))
	}

	visible := 0
	for _, item := range menuItems {
		if item.category == "私聊" { // 群聊不展示私聊菜单
			continue
		}
		visible++
	}
	seen := 0
	for i, md := range mdPages {
		plain := adapter.PlainText(md)
		bullets := bulletLines(md)
		seen += len(bullets)
		if got := len(plainBulletLines(plain)); got != len(bullets) {
			t.Fatalf("第 %d 页降级后条目数 %d != md 条目数 %d:\n%s", i+1, got, len(bullets), plain)
		}
		if strings.Contains(plain, "**") || strings.Contains(plain, "# ") {
			t.Fatalf("第 %d 页降级后仍残留 md 符号:\n%s", i+1, plain)
		}
		for _, usage := range bullets {
			if !strings.Contains(plain, usage) {
				t.Fatalf("第 %d 页降级后丢了条目 %q:\n%s", i+1, usage, plain)
			}
		}
	}
	if seen != visible {
		t.Fatalf("分页合计条目 %d != 可见条目 %d", seen, visible)
	}
}

// 没有打开过菜单时, 单独一句「下一页」不应被菜单劫持。
func TestMenuNextPageWithoutStateIsIgnored(t *testing.T) {
	s, _ := testService(t)
	if s.menu(event("2", "10", "下一页"), "下一页") {
		t.Fatal("没有分页状态时「下一页」不应被菜单消费")
	}
}

// 分类翻页也要能手输, 并且越界夹到最后一页。
func TestMenuCategoryPagingClamps(t *testing.T) {
	s, m := testService(t)
	ev := event("1", "10", "娱乐功能")
	text := menuSend(t, s, m, ev, "娱乐功能 99")
	if page, total := menuPageOf(t, text); page != total {
		t.Fatalf("分类页码越界应夹到 %d, got %d", total, page)
	}
	if !strings.Contains(text, "**娱乐**") {
		t.Fatalf("分类菜单丢失分组标题:\n%s", text)
	}
}
