package community

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gobot/core"
	data "gobot/store/community"
)

type menuItem struct {
	category, feature, usage string
	level                    int
	group                    bool
}

var menuItems = []menuItem{
	{"娱乐", "sign", "签到 / 查询", 0, false},
	{"娱乐", "fortune", "今日人品 / 抽签", 0, false},
	{"娱乐", "dice", ".rd / .r3d6 / .2r5d20+3", 0, false},
	{"娱乐", "transfer", "赠送 对方QQ 数量", 0, true},
	{"娱乐", "bank", "存款 数量 / 取款 数量 / 我的存款", 0, false},
	{"娱乐", "speech", "我的发言", 0, true},
	{"排行", "rank", "金币排行 / 经验排行 / 银行排行 / 签到排行 / 钓鱼排行", 0, false},
	{"排行", "rank", "今日发言排行 / 本月发言排行 / 累计发言排行", 0, true},
	{"农场", "farm", "我的农场 / 种子商店 / 开耕 格号", 0, false},
	{"农场", "farm", "种植 格号 作物 / 全部种植 作物 / 农场收割 格号 / 农场全部收割", 0, false},
	{"坐骑", "mount", "坐骑商店 / 购买坐骑 名称 / 我的坐骑 / 当前坐骑 / 设置坐骑 名称 / 取消坐骑", 0, false},
	{"钓鱼", "fishing", "鱼竿商店 / 购买鱼竿 名称 / 我的鱼竿 / 钓鱼 / 提竿", 0, false},
	{"群管", "management", "禁言 QQ 分钟 / 解禁 QQ / 移出 QQ / 群名片 QQ 内容", 20, true},
	{"群管", "management", "群名 内容 / 全体禁言 / 全体解禁 / 群公告 内容 / 撤回（引用目标消息）", 20, true},
	{"群管", "management", "警告 QQ / 查警告 QQ / 清空警告 QQ", 20, true},
	{"管理", "", "功能开关 / 开启功能 功能名 / 关闭功能 功能名 / 开启本群 / 关闭本群", 30, false},
	{"管理", "", "数据模式 / 数据模式 global|separate / 添加后台管理 QQ / 取消后台管理 QQ / 后台管理列表", 40, false},
	{"管理", "", "添加名单 black|white|gray QQ / 删除名单 类型 QQ / 查看名单 类型", 30, false},
	{"管理", "", "添加回复 精准|模糊 群聊|私聊|全部 权限 关键词|正文 / 删除回复 关键词 / 回复列表", 30, false},
	{"管理", "", "添加关键词 reply|warn|ban|kick|recall|black 关键词|正文 / 删除关键词 关键词 / 关键词列表", 30, false},
	{"管理", "", "设置事件 welcome|leave|admin|card 模板 / 删除事件 类型 / 事件列表", 30, false},
	{"管理", "", "设置菜单 all 标题$换行$$菜单$ / 删除菜单 类别 / 菜单设置", 30, false},
	{"私聊", "", "群列表 / 选择管理群 群号 / 当前管理群；选择后可使用管理命令", 30, false},
	{"主人", "", "添加超管 QQ / 取消超管 QQ / 超管列表 / 全局功能开关", 60, false},
	{"主人", "", "/ai on|off 开关本群AI / /ai settings 独立设置 / /ai mention on|off / /ai probability 0到1（在目标群操作）", 60, false},
	{"主人", "", "添加全局回复 … / 删除全局回复 关键词 / 全局回复列表", 60, false},
	{"主人", "", "添加全局名单 类型 QQ / 删除全局名单 类型 QQ / 查看全局名单 类型", 60, false},
	{"主人", "", "发放金币 QQ 数量 / 扣除金币 QQ 数量 / 全局审计", 60, false},
	{"主人", "", "私聊屏蔽 QQ / 取消私聊屏蔽 QQ / 退出群聊 / 设置群管理 QQ / 取消群管理 QQ", 60, false},
	{"主人", "", "开启私聊转发 / 关闭私聊转发 / 私聊转发状态 / 回复私聊 QQ 内容（仅私聊）", 60, false},
}

func validMenu(key string) bool {
	switch key {
	case "all", "娱乐", "排行", "农场", "坐骑", "钓鱼", "群管", "管理", "私聊", "主人":
		return true
	}
	return false
}

// menuPageSize 每页条目数。真机 msg_type=2 已确认列表/粗体/引用/标题可渲染
// (docs/qq-realdevice-probe.md §12), 10 条一页在手机上正好一屏多, 又不至于翻太多页。
const menuPageSize = 10

type menuPageState struct {
	category string
	page     int
}

var (
	menuNumberPage = regexp.MustCompile(`^(?:菜单|功能|/群娱|/community)\s*第?\s*(\d+)\s*页?$`)
	menuPageOnly   = regexp.MustCompile(`^第\s*(\d+)\s*页$`)
	menuCatPage    = regexp.MustCompile(`^(娱乐|农场|坐骑|钓鱼|排行|群管|管理|私聊|主人|超管)功能?\s*第?\s*(\d+)\s*页?$`)
)

func menuCategoryCommand(text string) (string, bool) {
	switch text {
	case "功能", "菜单", "功能菜单", "/群娱", "/community":
		return "all", true
	case "娱乐功能":
		return "娱乐", true
	case "农场功能":
		return "农场", true
	case "坐骑功能":
		return "坐骑", true
	case "钓鱼系统":
		return "钓鱼", true
	case "排行功能":
		return "排行", true
	case "群管功能":
		return "群管", true
	case "管理功能", "后台管理功能":
		return "管理", true
	case "主人功能":
		return "主人", true
	case "超管功能":
		return "管理", true
	case "私聊功能":
		return "私聊", true
	}
	return "", false
}

// parseMenuRequest 解析菜单与翻页指令。翻页必须是纯文本可手输的:
// 「下一页」「上一页」「菜单 2」「第2页」。delta!=0 表示相对当前页。
func parseMenuRequest(text string) (category string, page, delta int, ok bool) {
	switch text {
	case "下一页", "下页", "菜单下一页", "功能下一页":
		return "", 0, 1, true
	case "上一页", "上页", "菜单上一页", "功能上一页":
		return "", 0, -1, true
	}
	if category, ok := menuCategoryCommand(text); ok {
		return category, 1, 0, true
	}
	if m := menuCatPage.FindStringSubmatch(text); m != nil {
		category, _ := menuCategoryCommand(m[1] + "功能")
		page, _ := strconv.Atoi(m[2])
		return category, page, 0, true
	}
	if m := menuNumberPage.FindStringSubmatch(text); m != nil {
		page, _ := strconv.Atoi(m[1])
		return "", page, 0, true
	}
	if m := menuPageOnly.FindStringSubmatch(text); m != nil {
		page, _ := strconv.Atoi(m[1])
		return "", page, 0, true
	}
	return "", 0, 0, false
}

func menuStateKey(ev *core.Event) string {
	if ev.IsGroup() {
		return "g:" + ev.GroupID + "|u:" + ev.UserID
	}
	return "p:" + ev.UserID
}

func (s *Service) menuPage(key string) menuPageState {
	s.menuMu.Lock()
	defer s.menuMu.Unlock()
	return s.menuPages[key]
}

func (s *Service) setMenuPage(key string, state menuPageState) {
	s.menuMu.Lock()
	defer s.menuMu.Unlock()
	if len(s.menuPages) > 512 {
		// 只是翻页便利状态, 不是业务数据; 容量到顶直接清空, 不做过期扫描。
		s.menuPages = map[string]menuPageState{}
	}
	s.menuPages[key] = state
}

func menuTitle(category string) string {
	if category == "" || category == "all" {
		return "罐头喵 · 功能菜单"
	}
	return "罐头喵 · " + category + "功能"
}

func (s *Service) menu(ev *core.Event, text string) bool {
	switch text {
	case "我的权限":
		s.bot.Reply(ev, fmt.Sprintf("你的权限：%d（成员0 / QQ管理20 / 后台30 / QQ群主40 / 超管50 / 主人60）", s.level(ev.GroupID, ev.UserID)))
		return true
	case "我的警告":
		n, err := s.store.Warn(ev.GroupID, ev.UserID, 0)
		s.respond(ev, fmt.Sprintf("本群警告：%d 次", n), err)
		return true
	}
	category, page, delta, ok := parseMenuRequest(text)
	if !ok {
		return false
	}
	key := menuStateKey(ev)
	state := s.menuPage(key)
	if category == "" {
		category = state.category
	}
	if category == "" {
		category = "all"
	}
	if delta != 0 {
		// 没有打开过菜单时, 单独一句「下一页」不劫持。
		if state.category == "" {
			return false
		}
		page = state.page + delta
	}
	body, page, _ := s.renderMenu(ev, category, page)
	s.setMenuPage(key, menuPageState{category: category, page: page})

	global, err := s.store.Settings("")
	if err != nil {
		return true
	}
	template := global.Menus[category]
	if ev.IsGroup() {
		g, err := s.store.Settings(ev.GroupID)
		if err != nil {
			return true
		}
		if v, ok := g.Menus[category]; ok {
			template = v
		}
	}
	if template != "" {
		body = strings.ReplaceAll(s.render(template, ev), "$菜单$", body)
		s.plain(ev, body)
	} else {
		s.bot.Reply(ev, body)
	}
	return true
}

// renderMenu 生成一页 markdown 菜单。标题用 #, 分组用粗体行, 条目用无序列表,
// 说明与页码用引用块。翻页提示是纯文本可手输的, 不依赖按钮/卡片回调。
func (s *Service) renderMenu(ev *core.Event, category string, page int) (string, int, int) {
	level := s.level(ev.GroupID, ev.UserID)
	items := make([]menuItem, 0, len(menuItems))
	for _, m := range menuItems {
		if m.level > level || (m.group && !ev.IsGroup() && m.level == 0) {
			continue
		}
		if category != "all" && m.category != category {
			continue
		}
		if m.category == "私聊" && ev.IsGroup() {
			continue
		}
		if m.feature != "" && !s.enabled(ev.GroupID, m.feature) {
			continue
		}
		items = append(items, m)
	}
	if len(items) == 0 {
		body := fmt.Sprintf("# %s\n\n> 娱乐数据范围：%s\n\n> 当前场景或权限下没有已开启的项目\n", menuTitle(category), s.scope(ev))
		return body, 1, 1
	}
	total := (len(items) + menuPageSize - 1) / menuPageSize
	if page < 1 {
		page = 1
	}
	if page > total {
		page = total
	}
	start := (page - 1) * menuPageSize
	end := start + menuPageSize
	if end > len(items) {
		end = len(items)
	}
	var b strings.Builder
	b.WriteString("# " + menuTitle(category) + "\n\n")
	b.WriteString("> 娱乐数据范围：" + s.scope(ev) + "\n")
	last := ""
	for i := start; i < end; i++ {
		m := items[i]
		if m.category != last {
			b.WriteString("\n**" + m.category)
			// 跨页续排时标出「续」, 读者知道上一页还有同类条目。
			if page > 1 && i > 0 && items[i-1].category == m.category {
				b.WriteString("（续）")
			}
			b.WriteString("**\n\n")
			last = m.category
		}
		b.WriteString("- " + m.usage + "\n")
	}
	b.WriteString("\n> 第 " + strconv.Itoa(page) + "/" + strconv.Itoa(total) + " 页")
	if total > 1 {
		b.WriteString(" · 回复「下一页」继续，回复「菜单 N」跳页")
	}
	b.WriteString("\n\n> 我的权限 / 运行状态；AI 帮助用 /help\n")
	return b.String(), page, total
}

// Templates are rendered as literal text segments. No CQ, file, network or action interpreter.
func (s *Service) render(text string, ev *core.Event) string {
	now := s.now().In(s.loc)
	return strings.NewReplacer("$换行$", "\n", "$QQ$", ev.UserID, "$群号$", ev.GroupID, "$时间$", now.Format("2006-01-02 15:04:05"), "$昵称$", ev.UserID, "$操作者$", ev.OperatorID).Replace(text)
}
func (s *Service) customReply(ev *core.Event, text string) bool {
	global, err := s.store.Settings("")
	if err != nil {
		return true
	}
	rules := map[string]data.Rule{}
	for _, r := range global.Replies {
		rules[r.Key] = r
	}
	if ev.IsGroup() {
		g, err := s.store.Settings(ev.GroupID)
		if err != nil {
			return true
		}
		for _, r := range g.Replies {
			rules[r.Key] = r
		}
	}
	list := make([]data.Rule, 0, len(rules))
	for _, r := range rules {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Fuzzy != list[j].Fuzzy {
			return !list[i].Fuzzy
		}
		if len(list[i].Key) != len(list[j].Key) {
			return len(list[i].Key) > len(list[j].Key)
		}
		return list[i].Key < list[j].Key
	})
	level := -1
	for _, r := range list {
		if (r.Scene == "group" && !ev.IsGroup()) || (r.Scene == "private" && !ev.IsPrivate()) {
			continue
		}
		if text != r.Key && !(r.Fuzzy && strings.Contains(text, r.Key)) {
			continue
		}
		if r.MinLevel > 0 {
			if level < 0 {
				level = s.level(ev.GroupID, ev.UserID)
			}
			if level < r.MinLevel {
				continue
			}
		}
		s.plain(ev, s.render(r.Text, ev))
		return true
	}
	return false
}
