package ai

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gobot/services/skill"
)

func (s *Service) registerSkillTools() {
	workshop := NewTool("skill_workshop",
		"管理 AI 自建技能（SKILL.md）。技能会注入系统提示，教你在遇到某类任务时按已验证流程处理。action=list 列出技能；view 查看全文；create 新建 learned 技能（需要 name/description/content）；update 更新 learned 或 cloud 技能并保留旧版本；delete 移入回收站；history 查看历史版本；restore 按 version 恢复旧版本。内置 bundled 技能只读，可用同名 create 覆盖。create/update/delete/restore 属于高风险操作，非主人需审批。只沉淀可复用的流程/决策规则，用户偏好与一次性事实用记忆工具，不要把密钥写进技能。",
		map[string]*ToolParam{
			"action":      {Type: "string", Description: "操作：list / view / create / update / delete / history / restore", Enum: []string{"list", "view", "create", "update", "delete", "history", "restore"}},
			"name":        {Type: "string", Description: "技能名（小写字母、数字、连字符，1-64 位）"},
			"description": {Type: "string", Description: "单行用途说明，不超过 160 字符"},
			"content":     {Type: "string", Description: "SKILL.md 正文（Markdown，不包含 frontmatter）"},
			"version":     {Type: "integer", Description: "restore 时要恢复的历史版本号"},
		},
		[]string{"action"},
		s.skillWorkshopCallback,
	)
	workshop.Risk = RiskLow

	cloud := NewTool("skill_cloud",
		"从云技能仓库（ClawHub）搜索、审核并安装技能。action=search 按 query 搜索；inspect 查看 slug 的详情与 ClawHub 安全审计（decision/status/reasons）；install 下载并安装（必须远程审计通过且本地静态扫描无 critical 发现，否则拒绝）；update 按安装记录重新拉取最新版（name）。安装前先用 inspect 看审计结论；install/update 属于高风险操作，非主人需审批。",
		map[string]*ToolParam{
			"action":  {Type: "string", Description: "操作：search / inspect / install / update", Enum: []string{"search", "inspect", "install", "update"}},
			"query":   {Type: "string", Description: "search 的搜索词"},
			"slug":    {Type: "string", Description: "技能 slug（云仓库标识）"},
			"owner":   {Type: "string", Description: "可选，发布者 handle；同名 slug 冲突时用于精确指定"},
			"version": {Type: "string", Description: "可选，版本号；空=最新版"},
			"name":    {Type: "string", Description: "update 时已安装技能名"},
			"limit":   {Type: "integer", Description: "search 返回条数（默认 10，最多 20）"},
		},
		[]string{"action"},
		s.skillCloudCallback,
	)
	cloud.Risk = RiskLow
	cloud.Timeout = 90 * time.Second
	s.tools = append(s.tools, workshop, cloud)
}

func (s *Service) skillWorkshopCallback(ctx context.Context, args map[string]interface{}) (string, error) {
	if s.skillMgr == nil {
		return "", fmt.Errorf("技能功能尚未启用")
	}
	action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
	name := strings.TrimSpace(strArg(args, "name"))
	switch action {
	case "list":
		skills := s.skillMgr.List()
		if len(skills) == 0 {
			return "当前没有技能", nil
		}
		var b strings.Builder
		for _, sk := range skills {
			line := fmt.Sprintf("- %s [%s v%d] %s\n", sk.Name, sk.Origin, sk.Version, sk.Description)
			if sk.Origin == "cloud" && sk.Source != nil {
				line = fmt.Sprintf("- %s [%s %s@%s v%d] %s\n", sk.Name, sk.Origin, sk.Source.Owner, sk.Source.Version, sk.Version, sk.Description)
			}
			if len([]rune(b.String()+line)) > 3500 {
				b.WriteString("... 列表过长已截断\n")
				break
			}
			b.WriteString(line)
		}
		return b.String(), nil
	case "view":
		if name == "" {
			return "", fmt.Errorf("view 需要 name")
		}
		sk, ok := s.skillMgr.Get(name)
		if !ok {
			return "", fmt.Errorf("技能 %s 不存在", name)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "技能: %s\n来源: %s 版本: %d", sk.Name, sk.Origin, sk.Version)
		if sk.Description != "" {
			fmt.Fprintf(&b, "\n用途: %s", sk.Description)
		}
		if sk.Source != nil {
			fmt.Fprintf(&b, "\n云来源: %s %s@%s", sk.Source.Registry, sk.Source.Owner, sk.Source.Version)
		}
		if sk.Audit != nil {
			fmt.Fprintf(&b, "\n最近审计: decision=%s status=%s ok=%v", sk.Audit.Decision, sk.Audit.Status, sk.Audit.OK)
		}
		b.WriteString("\n\n" + sk.Content)
		return b.String(), nil
	case "create":
		sk, err := s.skillMgr.Create(name, strArg(args, "description"), strArg(args, "content"))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("已创建技能 %s（%s v%d）；下一轮对话起生效", sk.Name, sk.Origin, sk.Version), nil
	case "update":
		sk, err := s.skillMgr.Update(name, strArg(args, "description"), strArg(args, "content"))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("已更新技能 %s 到 v%d（旧版本已保存，可用 restore 回滚）", sk.Name, sk.Version), nil
	case "delete":
		if err := s.skillMgr.Delete(name); err != nil {
			return "", err
		}
		return fmt.Sprintf("已删除技能 %s（移入 .trash）", name), nil
	case "history":
		versions, err := s.skillMgr.History(name)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "技能 %s 的版本:\n", name)
		for _, v := range versions {
			mark := ""
			if v.Current {
				mark = "（当前）"
			}
			fmt.Fprintf(&b, "- v%d%s %s\n", v.Version, mark, v.UpdatedAt)
		}
		return b.String(), nil
	case "restore":
		sk, err := s.skillMgr.Restore(name, intArg(args, "version"))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("已将技能 %s 恢复到旧版本内容，并保存为新版本 v%d", sk.Name, sk.Version), nil
	default:
		return "", fmt.Errorf("未知 action: %s（可用 list/view/create/update/delete/history/restore）", action)
	}
}

func (s *Service) skillCloudCallback(ctx context.Context, args map[string]interface{}) (string, error) {
	if s.skillMgr == nil {
		return "", fmt.Errorf("技能功能尚未启用")
	}
	action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
	slug := strings.TrimSpace(strArg(args, "slug"))
	owner := strings.TrimSpace(strArg(args, "owner"))
	version := strings.TrimSpace(strArg(args, "version"))
	switch action {
	case "search":
		results, err := s.skillMgr.SearchCloud(ctx, strArg(args, "query"), intArg(args, "limit"))
		if err != nil {
			return "", err
		}
		if len(results) == 0 {
			return "云仓库没有匹配的技能", nil
		}
		var b strings.Builder
		for _, r := range results {
			summary := r.Summary
			if len([]rune(summary)) > 120 {
				summary = string([]rune(summary)[:120]) + "…"
			}
			fmt.Fprintf(&b, "- %s/%s（%s）%s\n", r.Owner, r.Slug, r.DisplayName, summary)
		}
		b.WriteString("\n安装前先 skill_cloud inspect 查看安全审计；install 时还会再次校验并本地扫描。")
		return b.String(), nil
	case "inspect":
		if slug == "" {
			return "", fmt.Errorf("inspect 需要 slug")
		}
		info, err := s.skillMgr.InspectCloud(ctx, slug, owner, version)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "技能: %s/%s（%s）版本: %s\n", info.Owner, info.Slug, info.DisplayName, info.Version)
		if info.Summary != "" {
			fmt.Fprintf(&b, "摘要: %s\n", info.Summary)
		}
		fmt.Fprintf(&b, "页面: %s\n安全审计: ok=%v decision=%s status=%s\n", info.SkillURL, info.Audit.OK, info.Audit.Decision, info.Audit.Status)
		if info.Audit.Summary != "" {
			fmt.Fprintf(&b, "审计摘要: %s\n", info.Audit.Summary)
		}
		if len(info.Audit.Reasons) > 0 {
			fmt.Fprintf(&b, "原因: %s\n", strings.Join(info.Audit.Reasons, "；"))
		}
		if info.Audit.AuditURL != "" {
			fmt.Fprintf(&b, "审计页: %s\n", info.Audit.AuditURL)
		}
		if info.Audit.OK {
			b.WriteString("结论: 远程审计通过；可用 install 安装（安装时仍会做本地安全扫描）")
		} else {
			b.WriteString("结论: 远程审计未通过或不可用，install 会拒绝")
		}
		return b.String(), nil
	case "install":
		if slug == "" {
			return "", fmt.Errorf("install 需要 slug")
		}
		sk, err := s.skillMgr.InstallCloud(ctx, slug, owner, version)
		if err != nil {
			return "", err
		}
		return formatInstalledSkill(sk), nil
	case "update":
		name := strings.TrimSpace(strArg(args, "name"))
		if name == "" {
			name = slug
		}
		if name == "" {
			return "", fmt.Errorf("update 需要 name 或 slug")
		}
		sk, err := s.skillMgr.UpdateCloud(ctx, name)
		if err != nil {
			return "", err
		}
		return formatInstalledSkill(sk), nil
	default:
		return "", fmt.Errorf("未知 action: %s（可用 search/inspect/install/update）", action)
	}
}

func formatInstalledSkill(sk *skill.Skill) string {
	var b strings.Builder
	if sk.Source != nil {
		fmt.Fprintf(&b, "已安装云技能 %s（%s v%d，来源 %s@%s）", sk.Name, sk.Origin, sk.Version, sk.Source.Owner, sk.Source.Version)
	} else {
		fmt.Fprintf(&b, "已安装云技能 %s（%s v%d）", sk.Name, sk.Origin, sk.Version)
	}
	if sk.Audit != nil {
		fmt.Fprintf(&b, "\n安全审计: decision=%s status=%s ok=%v", sk.Audit.Decision, sk.Audit.Status, sk.Audit.OK)
	}
	if len(sk.Findings) > 0 {
		b.WriteString("\n本地扫描提示:\n" + skill.FormatFindings(sk.Findings))
	}
	b.WriteString("\n下一轮对话起生效。")
	return b.String()
}
