package core

import (
	"context"
	"fmt"
)

// Event 是平台无关的入站事件。UserID/GroupID 为平台标识(QQ 官方机器人使用 openid),
// 不是 QQ 号; MessageID 为不透明的消息标识, 只能用于回传给平台, 不能做运算。
type Event struct {
	Type        string // message / notice / request
	DetailType  string // group / private
	NoticeType  string // group_increase / group_decrease / bot_added / bot_removed / friend_add / friend_del
	RequestType string // group
	SubType     string // 群成员进群方式等细分
	SelfID      string // 机器人自身标识
	UserID      string // 发送者标识
	GroupID     string // 群标识; 私聊为空
	MemberID    string // 发送者在群内的成员标识(群管理接口使用), 私聊为空
	MessageID   string // 消息标识
	EventID     string // 平台事件标识(响应事件类消息时使用)
	Message     []Segment
	RawMessage  string
	OperatorID  string                 // 操作者标识(入群/退群等通知)
	Comment     string                 // request 事件的验证信息/入群理由
	Flag        string                 // request 事件的审批标识(SetGroupAddRequest 使用)
	File        map[string]interface{} // 文件类通知的附加信息
	Nickname    string                 // 发送者显示名(群内优先使用群名片)
	Role        string                 // 发送者群内身份: member / admin / owner
	Time        int64                  // 事件时间(Unix 秒)
	Mentioned   bool                   // 消息明确 @ 了机器人
}

// Segment 是平台无关的消息段。约定类型:
// text{text} / at{qq,name} / image{file,url} / record{file,url} /
// video{file,url} / file{file,url,name,size} / reply{id}
type Segment struct {
	Type string                 `json:"type"`
	Data map[string]interface{} `json:"data"`
}

func (e *Event) IsGroup() bool   { return e.DetailType == "group" }
func (e *Event) IsPrivate() bool { return e.DetailType == "private" }

// IsMentioned 判断消息是否 @ 了指定标识(或 @全体)
func (e *Event) IsMentioned(selfID string) bool {
	if e.Mentioned {
		return true
	}
	for _, seg := range e.Message {
		if seg.Type != "at" {
			continue
		}
		if qq := segmentID(seg.Data["qq"]); qq == "all" || (selfID != "" && qq == selfID) {
			return true
		}
	}
	return false
}

// IsMentionedByUser 判断消息是否包含 @指定用户
func (e *Event) IsMentionedByUser(userID string) bool {
	for _, seg := range e.Message {
		if seg.Type == "at" && segmentID(seg.Data["qq"]) == userID {
			return true
		}
	}
	return false
}

func segmentID(v interface{}) string {
	switch value := v.(type) {
	case string:
		return value
	case nil:
		return ""
	default:
		return fmt.Sprint(value)
	}
}

// ReplyID 提取引用回复(reply)消息段的被引用消息 ID, 无则返回空串
func (e *Event) ReplyID() string {
	for _, seg := range e.Message {
		if seg.Type == "reply" {
			return segmentID(seg.Data["id"])
		}
	}
	return ""
}

// AtIDs 返回消息中所有 at 段的标识("all" 跳过)
func (e *Event) AtIDs() []string {
	var ids []string
	for _, seg := range e.Message {
		if seg.Type != "at" {
			continue
		}
		if qq := segmentID(seg.Data["qq"]); qq != "" && qq != "all" {
			ids = append(ids, qq)
		}
	}
	return ids
}

func (e *Event) Text() string {
	var s string
	for _, seg := range e.Message {
		if seg.Type == "text" {
			if t, ok := seg.Data["text"].(string); ok {
				s += t
			}
		}
	}
	return s
}

// DisplayName 返回发送者的可读名称, 平台未提供昵称时退化为标识前缀
func (e *Event) DisplayName() string {
	if e.Nickname != "" {
		return e.Nickname
	}
	if len(e.UserID) > 8 {
		return "用户" + e.UserID[:8]
	}
	if e.UserID != "" {
		return "用户" + e.UserID
	}
	return "用户"
}

// HasImage 判断消息是否包含图片
func (e *Event) HasImage() bool {
	for _, seg := range e.Message {
		if seg.Type == "image" {
			return true
		}
	}
	return false
}

func TextSegment(text string) Segment {
	return Segment{Type: "text", Data: map[string]interface{}{"text": text}}
}

// ImageSegment 构造图片段, file 可为 URL、本机路径或 base64:// 前缀数据
func ImageSegment(file string) Segment {
	return Segment{Type: "image", Data: map[string]interface{}{"file": file}}
}

// RecordSegment 语音消息段
func RecordSegment(file string) Segment {
	return Segment{Type: "record", Data: map[string]interface{}{"file": file}}
}

// FileSegment 文件消息段
func FileSegment(file, name string) Segment {
	return Segment{Type: "file", Data: map[string]interface{}{"file": file, "name": name}}
}

// ReplySegment 引用回复指定消息
func ReplySegment(id string) Segment {
	return Segment{Type: "reply", Data: map[string]interface{}{"id": id}}
}

func AtSegment(uid string) Segment {
	return Segment{Type: "at", Data: map[string]interface{}{"qq": uid}}
}

// CtxEventKey context key 类型(避免裸 string key 碰撞), 存放当前处理的 *Event
type CtxEventKey struct{}

// WithEvent 将事件注入 context, 供工具/服务链取用
func WithEvent(ctx context.Context, ev *Event) context.Context {
	return context.WithValue(ctx, CtxEventKey{}, ev)
}

// EventFrom 从 context 取当前事件, 无则返回 nil
func EventFrom(ctx context.Context) *Event {
	ev, _ := ctx.Value(CtxEventKey{}).(*Event)
	return ev
}
