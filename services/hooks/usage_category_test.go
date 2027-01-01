package hooks

import (
	"testing"

	"gobot/core"
	hookstore "gobot/store/hooks"
)

// 分桶规则：整批都是后台工具完成才记 aux:bgtool；混入子代理/定时任务事件
// 时仍记 aux:hook，绝不把别人的成本算到后台工具头上。
func TestHookUsageCategorySplitsBackgroundToolBucket(t *testing.T) {
	bg := func() hookstore.Event {
		return hookstore.Event{TaskID: "bg-1", Event: hookstore.EventToolBackground}
	}
	sub := func() hookstore.Event {
		return hookstore.Event{TaskID: "sa-1", Event: "finished"}
	}
	cases := []struct {
		name   string
		events []hookstore.Event
		want   string
	}{
		{"空批次", nil, core.UsageCategoryAux + "hook"},
		{"单条后台工具", []hookstore.Event{bg()}, core.UsageCategoryAux + "bgtool"},
		{"多条后台工具合并", []hookstore.Event{bg(), bg(), bg()}, core.UsageCategoryAux + "bgtool"},
		{"混入子代理", []hookstore.Event{bg(), sub()}, core.UsageCategoryAux + "hook"},
		{"只有子代理", []hookstore.Event{sub()}, core.UsageCategoryAux + "hook"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hookUsageCategory(tc.events); got != tc.want {
				t.Fatalf("category=%q, want %q", got, tc.want)
			}
		})
	}
}
