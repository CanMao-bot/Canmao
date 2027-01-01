package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tencent-connect/botgo/constant"

	"gobot/core"
)

// recordedRequest 是测试平台收到的一次请求。
type recordedRequest struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   map[string]interface{}
}

// fakePlatform 模拟官方平台的 HTTP 接口。
type fakePlatform struct {
	mu       sync.Mutex
	requests []recordedRequest
	token    string
	tokenErr int // 非 0 时令牌接口返回该业务错误码
	// messageErrcode 非 0 时, 带 msg_id 的消息请求返回该错误码, 用于模拟被动回复额度用尽。
	messageErrcode int
	// markdownErrcode 非 0 时, msg_type=2 的请求返回该错误码, 用于模拟无 markdown 模板权限。
	markdownErrcode int
	sent           int
	handler        http.Handler
}

func (p *fakePlatform) record(r *http.Request) recordedRequest {
	req := recordedRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone()}
	if r.Body != nil {
		raw := make([]byte, 1<<20)
		if n, _ := r.Body.Read(raw); n > 0 {
			_ = json.Unmarshal(raw[:n], &req.Body)
		}
	}
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return req
}

func (p *fakePlatform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	req := p.record(r)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/app/getAppAccessToken"):
		if p.tokenErr != 0 {
			_, _ = w.Write([]byte(qqTestJSON(map[string]interface{}{"code": p.tokenErr, "message": "invalid appid or secret"})))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"` + p.token + `","expires_in":"7200"}`))
	case req.Path == "/users/@me":
		_, _ = w.Write([]byte(`{"id":"1000","username":"测试机器人","bot":true}`))
	case req.Path == "/v2/groups/G10/bot_state":
		_, _ = w.Write([]byte(`{"member_openid":"BOT","member_role":"admin"}`))
	case strings.Contains(req.Path, "/messages/") && r.Method == http.MethodDelete:
		_, _ = w.Write([]byte(`{}`))
	case strings.HasSuffix(req.Path, "/messages"):
		if p.markdownErrcode != 0 && intValue(req.Body["msg_type"]) == 2 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(qqTestJSON(map[string]interface{}{"err_code": p.markdownErrcode, "message": "消息发送失败，无markdown模板权限", "trace_id": "trace-md"})))
			return
		}
		if _, hasMsgID := req.Body["msg_id"]; hasMsgID && p.messageErrcode != 0 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(qqTestJSON(map[string]interface{}{"err_code": p.messageErrcode, "message": "被动回复时间或次数超限", "trace_id": "trace-1"})))
			return
		}
		p.sent++
		_, _ = w.Write([]byte(`{"id":"ROBOT1.0_sent` + strconv.Itoa(p.sent) + `","timestamp":"2026-12-08T10:00:00+08:00","ext_info":{"ref_idx":"REFIDX_` + strconv.Itoa(p.sent) + `"}}`))
	case strings.Contains(req.Path, "/approval_join_request/"), strings.HasSuffix(req.Path, "/restrict_chat_setting"), strings.HasSuffix(req.Path, "/batch_remove_members"), strings.HasSuffix(req.Path, "/member_blacklist") && r.Method == http.MethodPost:
		_, _ = w.Write([]byte(`{}`))
	case strings.HasSuffix(req.Path, "/files"):
		_, _ = w.Write([]byte(`{"file_uuid":"u1","file_info":"FILE_INFO","ttl":300}`))
	case strings.HasSuffix(req.Path, "/members") && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(`{"members":[{"member_openid":"U3","username":"成员三","member_role":"member"},{"member_openid":"BOT","username":"机器人","member_role":"admin"}],"next_cursor":""}`))
	default:
		if p.handler != nil {
			p.handler.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"err_code":40400,"message":"not found"}`))
	}
}

func qqTestJSON(v interface{}) string { b, _ := json.Marshal(v); return string(b) }

// newTestBot 把适配层接到模拟平台上。
func newTestBot(t *testing.T) (*QQBot, *fakePlatform) {
	t.Helper()
	platform := &fakePlatform{token: "ACCESS_TOKEN"}
	server := httptest.NewServer(platform)
	t.Cleanup(server.Close)
	oldAPI, oldToken := constant.APIDomain, constant.TokenDomain
	constant.APIDomain, constant.TokenDomain = server.URL, server.URL
	t.Cleanup(func() { constant.APIDomain, constant.TokenDomain = oldAPI, oldToken })
	bot, err := New(Config{AppID: "APPID", Secret: "SECRET"})
	if err != nil {
		t.Fatal(err)
	}
	return bot, platform
}

// lastRequest 返回最近一次满足条件的请求; 忽略其它测试遗留的后台刷新请求。
func (p *fakePlatform) lastRequest(match func(recordedRequest) bool) recordedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.requests) - 1; i >= 0; i-- {
		if match(p.requests[i]) {
			return p.requests[i]
		}
	}
	return recordedRequest{}
}

func (p *fakePlatform) sendRequests() []map[string]interface{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []map[string]interface{}
	for _, r := range p.requests {
		if strings.HasSuffix(r.Path, "/messages") && r.Method == http.MethodPost {
			out = append(out, r.Body)
		}
	}
	return out
}

func TestNewRequiresCredentials(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("empty credentials accepted")
	}
}

func TestVerifyReportsPlatformBusinessErrors(t *testing.T) {
	bot, platform := newTestBot(t)
	if err := bot.Verify(); err != nil {
		t.Fatal("valid credentials rejected", err)
	}
	platform.tokenErr = 100016
	bot.resetAuth()
	if err := bot.Verify(); err == nil || !strings.Contains(err.Error(), "100016") {
		t.Fatal("platform business error not surfaced", err)
	}
}

func atMessage(id, content string, extra string) wsFrame {
	return wsFrame{T: eventGroupATMessage, ID: "EVENT_" + id, D: json.RawMessage(`{"id":"` + id + `","group_openid":"G10","author":{"id":"U1","member_openid":"M1","username":"小明","member_nickname":"群名片","member_role":"admin"},"content":"` + content + `","timestamp":"2026-12-08T10:00:00+08:00","message_scene":{"ext":["msg_idx=REFIDX_` + id + `"]}` + extra + `}`)}
}

func TestGroupMentionEventBecomesPlatformNeutralEvent(t *testing.T) {
	bot, platform := newTestBot(t)
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	bot.dispatch(atMessage("MSG1", "你好", ""))

	if len(got) != 1 {
		t.Fatalf("events=%d", len(got))
	}
	ev := got[0]
	if ev.Type != "message" || !ev.IsGroup() || ev.GroupID != "G10" || ev.UserID != "U1" || ev.MemberID != "M1" ||
		ev.MessageID != "MSG1" || ev.EventID != "EVENT_MSG1" || !ev.Mentioned || ev.RawMessage != "你好" {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if ev.Nickname != "群名片" || ev.Role != "admin" || ev.Time == 0 {
		t.Fatalf("sender details lost: %+v", ev)
	}
	// 同一条消息被平台重复推送时只处理一次。
	bot.dispatch(atMessage("MSG1", "你好", ""))
	if len(got) != 1 {
		t.Fatal("duplicate delivery processed twice")
	}
	// 回复优先作为被动消息发送, 并带上触发消息的 ID 与递增的序号。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first, err := bot.SendMessageWithReceipt(ctx, "G10", "", []core.Segment{core.TextSegment("收到")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bot.SendMessageWithReceipt(ctx, "G10", "", []core.Segment{core.TextSegment("第二条")}); err != nil {
		t.Fatal(err)
	}
	sent := platform.sendRequests()
	if len(sent) != 2 || sent[0]["msg_id"] != "MSG1" || sent[0]["msg_seq"] != float64(1) ||
		sent[1]["msg_id"] != "MSG1" || sent[1]["msg_seq"] != float64(2) {
		t.Fatal("passive reply anchor or sequence wrong", sent)
	}
	if sent[0]["msg_type"] != float64(0) || sent[0]["content"] != "收到" {
		t.Fatal("text payload wrong", sent[0])
	}
	headers := platform.lastRequest(func(r recordedRequest) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/messages")
	}).Header
	if headers.Get("Authorization") != "QQBot ACCESS_TOKEN" || headers.Get("X-Union-Appid") != "APPID" {
		t.Fatal("authentication headers missing", headers)
	}
	// 发出的消息进入近期记录, 可供引用查看; 引用时使用平台返回的引用索引。
	info, err := bot.GetMessage(first)
	if err != nil || first == "" || info.RawMessage != "收到" || info.Role != "assistant" {
		t.Fatal("sent message not recorded", info, err)
	}
	if _, err := bot.GetMessage("unknown"); err == nil {
		t.Fatal("unknown message resolved")
	}
}

func TestFullGroupMessageResolvesMentionsAndQuotes(t *testing.T) {
	bot, _ := newTestBot(t)
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	quoted := `,"message_type":103,"msg_elements":[{"msg_idx":"REFIDX_old","message_type":0,"content":"被引用的内容"}],"message_scene":{"ext":["msg_idx=REFIDX_new","ref_msg_idx=REFIDX_old"]}`
	frame := wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"MSG2","group_openid":"G10","author":{"id":"U2","member_openid":"M2","username":"小红"},"content":"<@M3> 看看这个","mentions":[{"id":"U3","member_openid":"M3","username":"成员三"}],"timestamp":"2026-12-08T10:00:00+08:00","attachments":[{"url":"https://example.com/a.png","content_type":"image/png","filename":"a.png"},{"url":"https://example.com/b.zip","content_type":"file","filename":"b.zip","size":10}]` + quoted + `}`)}
	bot.dispatch(frame)
	if len(got) != 1 {
		t.Fatalf("events=%d", len(got))
	}
	ev := got[0]
	if ev.Mentioned || ev.RawMessage != "@成员三 看看这个" {
		t.Fatalf("mention names not resolved: %q", ev.RawMessage)
	}
	types := []string{}
	for _, seg := range ev.Message {
		types = append(types, seg.Type)
		if seg.Type == "file" && seg.Data["name"] != "b.zip" || seg.Type == "image" && seg.Data["url"] != "https://example.com/a.png" {
			t.Fatal("attachment lost", seg)
		}
	}
	if strings.Join(types, ",") != "reply,at,text,image,file" {
		t.Fatal("attachment segments missing", types)
	}
	if ids := ev.AtIDs(); len(ids) != 1 || ids[0] != "U3" {
		t.Fatal("mention identifier wrong", ids)
	}
	if ev.ReplyID() != "REFIDX_old" {
		t.Fatal("quoted message reference lost", ev.ReplyID())
	}
	if info, err := bot.GetMessage("REFIDX_old"); err != nil || info.RawMessage != "被引用的内容" {
		t.Fatal("quoted content not recorded", info, err)
	}
	// 被引用的机器人消息按消息 ID 匹配, 而不是按引用索引。
	bot.history.recordSent(sendTarget{groupID: "G10"}, "ROBOT1.0_mine", "REFIDX_mine", "assistant", "1000", "机器人", "提示")
	other := wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"MSG3","group_openid":"G10","author":{"id":"U2","member_openid":"M2"},"content":"同意","message_scene":{"ext":["msg_idx=REFIDX_x","ref_msg_idx=REFIDX_mine"]}}`)}
	bot.dispatch(other)
	if got[1].ReplyID() != "ROBOT1.0_mine" {
		t.Fatal("quote of a bot message did not resolve to its message ID", got[1].ReplyID())
	}
}

func TestPrivateEventAndEmptyTargets(t *testing.T) {
	bot, platform := newTestBot(t)
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	bot.dispatch(wsFrame{T: eventC2CMessage, D: json.RawMessage(`{"id":"P1","author":{"id":"USER_A","user_openid":"USER_A","username":"朋友"},"content":"在吗","timestamp":"2026-12-08T10:00:00+08:00"}`)})
	if len(got) != 1 || !got[0].IsPrivate() || got[0].GroupID != "" || got[0].UserID != "USER_A" || got[0].MemberID != "" {
		t.Fatalf("private event wrong: %+v", got)
	}
	if _, err := bot.SendMessageWithReceipt(context.Background(), "", "", []core.Segment{core.TextSegment("x")}); err == nil {
		t.Fatal("message without a target was sent")
	}
	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment("   ")}); err == nil {
		t.Fatal("blank message was sent")
	}
	ctx := context.Background()
	if _, err := bot.SendMessageWithReceipt(ctx, "", "USER_A", []core.Segment{core.TextSegment("在的")}); err != nil {
		t.Fatal(err)
	}
	sent := platform.sendRequests()
	if len(sent) != 1 || sent[0]["msg_id"] != "P1" {
		t.Fatal("private reply not anchored to the received message", sent)
	}
}

func TestPassiveExhaustionFallsBackToActiveMessage(t *testing.T) {
	bot, platform := newTestBot(t)
	platform.messageErrcode = codePassiveExhausted
	bot.SetEventHandler(func(ev *core.Event) {})
	bot.dispatch(atMessage("MSG9", "你好", ""))
	ctx := context.Background()
	if _, err := bot.SendMessageWithReceipt(ctx, "G10", "", []core.Segment{core.TextSegment("第一条")}); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.SendMessageWithReceipt(ctx, "G10", "", []core.Segment{core.TextSegment("第二条")}); err != nil {
		t.Fatal(err)
	}
	sent := platform.sendRequests()
	// 第一次先尝试被动回复, 被平台拒绝后降级为主动消息; 锚点随即作废, 之后直接作为主动消息。
	if len(sent) != 3 {
		t.Fatal("unexpected request count", sent)
	}
	if _, ok := sent[0]["msg_id"]; !ok {
		t.Fatal("first attempt should be passive", sent[0])
	}
	for i := 1; i < 3; i++ {
		if _, ok := sent[i]["msg_id"]; ok {
			t.Fatal("active message still carries a message anchor", sent[i])
		}
	}
}

func TestLongTextAndMediaAreSentAsSeparateMessages(t *testing.T) {
	bot, platform := newTestBot(t)
	long := strings.Repeat("长", 2100)
	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{
		core.TextSegment(long), core.ImageSegment("https://example.com/cat.png"), core.AtSegment("U3"), core.TextSegment("结束"),
	}); err != nil {
		t.Fatal(err)
	}
	sent := platform.sendRequests()
	if len(sent) != 4 {
		t.Fatal("expected three text messages and one media message", len(sent))
	}
	if sent[2]["msg_type"] != float64(7) || sent[2]["media"].(map[string]interface{})["file_info"] != "FILE_INFO" {
		t.Fatal("media message not built from the upload result", sent[2])
	}
	// 未知昵称的 at 段不会把标识输出到群里。
	if sent[3]["content"] != "结束" {
		t.Fatal("unknown mention leaked an identifier", sent[3])
	}
	upload := platform.lastRequest(func(r recordedRequest) bool { return strings.HasSuffix(r.Path, "/files") })
	if upload.Path != "/v2/groups/G10/files" || upload.Body["url"] != "https://example.com/cat.png" || upload.Body["file_type"] != float64(1) {
		t.Fatal("media upload request wrong", upload)
	}
}

func TestCallQQAPIFillsPathAndTranslatesFriendlyParams(t *testing.T) {
	bot, platform := newTestBot(t)
	ctx := context.Background()
	if _, err := bot.CallQQAPI(ctx, "not_a_catalog_action", nil); err == nil {
		t.Fatal("unknown action accepted")
	}
	if _, err := bot.CallQQAPI(ctx, "get_group_member_list", map[string]interface{}{}); err == nil {
		t.Fatal("missing path parameter accepted")
	}
	raw, err := bot.CallQQAPI(ctx, "get_group_member_list", map[string]interface{}{"group_id": "G10", "cursor": "c1"})
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Members []map[string]interface{} `json:"members"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Members) != 2 {
		t.Fatal(string(raw), err)
	}
	listReq := platform.lastRequest(func(r recordedRequest) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/members")
	})
	if listReq.Method != http.MethodGet || listReq.Path != "/v2/groups/G10/members" || listReq.Query != "cursor=c1" {
		t.Fatal("path or query wrong", listReq)
	}
	// 机器人在群里见过该成员后, 用户标识会被转换为群管理接口使用的成员标识。
	bot.SetEventHandler(func(ev *core.Event) {})
	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"MSG8","group_openid":"G10","author":{"id":"U2","member_openid":"M2"},"content":"<@M3> hi","mentions":[{"id":"U3","member_openid":"M3","username":"成员三"}]}`)})
	if _, err := bot.CallQQAPI(ctx, "set_group_ban", map[string]interface{}{"group_id": "G10", "user_id": "U3", "duration": float64(120)}); err != nil {
		t.Fatal(err)
	}
	banReq := platform.lastRequest(func(r recordedRequest) bool { return strings.HasSuffix(r.Path, "/restrict_chat_setting") })
	members := banReq.Body["members"].([]interface{})
	entry := members[0].(map[string]interface{})
	if banReq.Path != "/v2/groups/G10/restrict_chat_setting" || banReq.Method != http.MethodPost || entry["op"] != "add" || entry["member_openid"] != "M3" {
		t.Fatal("mute request wrong", banReq.Body)
	}
	if expire, _ := entry["mute_expire_at"].(string); !strings.HasSuffix(expire, "+08:00") {
		t.Fatal("mute expiry must use the platform's RFC3339 format", expire)
	}
	if _, err := bot.CallQQAPI(ctx, "set_group_kick", map[string]interface{}{"group_id": "G10", "user_id": float64(7)}); err != nil {
		t.Fatal(err)
	}
}

func TestCallQQAPIRejectsInvalidModerationInput(t *testing.T) {
	bot, _ := newTestBot(t)
	for _, invalid := range []struct {
		action string
		params map[string]interface{}
	}{
		{"set_group_ban", map[string]interface{}{"group_id": "G10", "user_id": "U3", "duration": float64(-1)}},
		{"set_group_blacklist", map[string]interface{}{"group_id": "G10", "op": "toggle", "user_ids": []interface{}{"U3"}}},
		{"set_group_blacklist", map[string]interface{}{"group_id": "G10", "op": "add", "user_ids": []interface{}{}}},
		{"send_group_message", map[string]interface{}{"group_id": "G10"}},
	} {
		action, params := invalid.action, invalid.params
		if _, err := bot.CallQQAPI(context.Background(), action, params); err == nil {
			t.Fatal("invalid parameters accepted", action)
		}
	}
}

func TestAPIErrorsCarryPlatformCode(t *testing.T) {
	bot, _ := newTestBot(t)
	_, err := bot.CallQQAPI(context.Background(), "get_group_info", map[string]interface{}{"group_id": "MISSING"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 40400 || apiErr.Status != http.StatusNotFound || !strings.Contains(err.Error(), "40400") {
		t.Fatalf("platform error not mapped: %v", err)
	}
	if APIErrorCode(errors.New("plain")) != 0 {
		t.Fatal("plain error reported a platform code")
	}
}

func TestJoinRequestRoundTripAndRetract(t *testing.T) {
	bot, platform := newTestBot(t)
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	bot.dispatch(wsFrame{T: "GROUP_JOIN_REQUEST", D: json.RawMessage(`{"group_openid":"G10","join_request_id":"REQ1","member_openid":"M7","username":"申请人","apply_at":"2026-12-08T10:00:00+08:00","apply_source":"invited","invited_by":"M1","verify_info":{"method":"verify_message","verify_message":"来学习的"}}`)})
	if len(got) != 1 || got[0].Type != "request" || got[0].RequestType != "group" || got[0].Flag == "" || got[0].Nickname != "申请人" || !strings.Contains(got[0].Comment, "来学习的") {
		t.Fatalf("join request event wrong: %+v", got)
	}
	if err := bot.SetGroupAddRequest(got[0].Flag, false, "不符合要求"); err != nil {
		t.Fatal(err)
	}
	req := platform.lastRequest(func(r recordedRequest) bool { return strings.Contains(r.Path, "/approval_join_request/") })
	if req.Path != "/v2/groups/G10/approval_join_request/M7" || req.Body["op"] != "decline" || req.Body["join_request_id"] != "REQ1" || req.Body["reject_reason"] != "不符合要求" {
		t.Fatal("approval request wrong", req.Path, req.Body)
	}
	if err := bot.SetGroupAddRequest("malformed", true, ""); err == nil {
		t.Fatal("malformed flag accepted")
	}
	bot.dispatch(atMessage("MSG4", "要撤回的内容", ""))
	if err := bot.DeleteMessage("G10", "U1", "MSG4"); err != nil {
		t.Fatal(err)
	}
	retract := platform.lastRequest(func(r recordedRequest) bool { return r.Method == http.MethodDelete })
	if retract.Method != http.MethodDelete || retract.Path != "/v2/groups/G10/messages/MSG4" {
		t.Fatal("retract request wrong", retract.Method, retract.Path)
	}
	// 目标未知时从近期记录推断消息所在的会话。
	if err := bot.DeleteMessage("", "", "MSG4"); err != nil {
		t.Fatal(err)
	}
	if err := bot.DeleteMessage("", "", "never-seen"); err == nil {
		t.Fatal("retract without a known target accepted")
	}
}

func TestBotMemberIdentityIsCachedWithoutDecidingMentions(t *testing.T) {
	bot, _ := newTestBot(t)
	bot.dispatch(atMessage("MSG5", "你好", ""))
	deadline := time.Now().Add(3 * time.Second)
	for bot.SelfMemberID("G10") != "BOT" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bot.SelfMemberID("G10") != "BOT" || bot.SelfID() != "1000" && bot.SelfID() != "" {
		t.Fatal("bot member identity was not refreshed", bot.SelfMemberID("G10"), bot.SelfID())
	}
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	// 正文里出现机器人的成员标识但没有 mentions[].is_you 时不算 @:
	// 键缺失/空数组/@别人 都会走到同一条路径。
	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"MSG6","group_openid":"G10","author":{"id":"U2","member_openid":"M2"},"content":"<@BOT> 在吗"}`)})
	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"MSG7","group_openid":"G10","author":{"id":"U2","member_openid":"M2"},"content":"<@M3> 在吗"}`)})
	if len(got) != 2 || got[0].Mentioned || got[1].Mentioned {
		t.Fatal("content markers alone must not be treated as a mention")
	}
	if ev := got[0]; ev.RawMessage != "在吗" {
		t.Fatalf("unknown mention marker not dropped: %q", ev.RawMessage)
	}
	// 平台明确标了 is_you 才算 @。
	bot.dispatch(wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"MSG8","group_openid":"G10","author":{"id":"U2","member_openid":"M2"},"content":"<@BOT> 在吗","mentions":[{"id":"U9","member_openid":"BOT","is_you":true}]}`)})
	if len(got) != 3 || !got[2].Mentioned || !got[2].IsMentioned("") {
		t.Fatal("is_you mention not detected", len(got))
	}
}

func TestNoticeEventsMapToGroupLifecycle(t *testing.T) {
	bot, _ := newTestBot(t)
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	bot.dispatch(wsFrame{T: "GROUP_MEMBER_ADD", D: json.RawMessage(`{"group_openid":"G10","member_openid":"M8","timestamp":1784276757}`)})
	bot.dispatch(wsFrame{T: "GROUP_DEL_ROBOT", D: json.RawMessage(`{"group_openid":"G10","op_member_openid":"M1","timestamp":1784276535}`)})
	bot.dispatch(wsFrame{T: "GROUP_MSG_REJECT", D: json.RawMessage(`{"group_openid":"G10"}`)})
	if len(got) != 2 || got[0].NoticeType != "group_increase" || got[0].MemberID != "M8" || got[1].NoticeType != "bot_removed" || got[1].OperatorID != "M1" {
		t.Fatalf("notice mapping wrong: %+v", got)
	}
}

func TestCloseReasonsAdjustSessionState(t *testing.T) {
	bot, _ := newTestBot(t)
	// B17 起 1<<31 默认不声明; 这条测试验证的是 4014 的分级顺序,
	// 所以显式把实验位打开, 才能断言"第一次先摘 1<<31"。
	bot.fullGroupMsg.Store(true)
	sess := &gatewaySession{cli: bot}
	if err := sess.closeReason(&websocket.CloseError{Code: closeBotBanned}); !errors.Is(err, errBotUnavailable) {
		t.Fatal("bot ban not recognized", err)
	}
	// 4014 是分级降级: 第一次只摘 1<<31(全量群消息), 群成员事件仍在;
	// 第二次才摘 1<<24。这里保留原断言的意图(4014 必须真的摘掉东西),
	// 但按分级顺序断言, 而不是要求一次摘光。
	if err := sess.closeReason(&websocket.CloseError{Code: closeIntentsDisallowed}); err == nil || bot.fullGroupMsg.Load() || !bot.memberEvents.Load() {
		t.Fatal("first 4014 must drop only the full-group-message intent", err)
	}
	if err := sess.closeReason(&websocket.CloseError{Code: closeIntentsDisallowed}); err == nil || bot.memberEvents.Load() {
		t.Fatal("second 4014 must drop the member-event intent", err)
	}
	bot.sessionID = "s"
	if err := sess.closeReason(&websocket.CloseError{Code: closeSessionTimeout}); err == nil || bot.sessionID != "" {
		t.Fatal("stale session kept", err)
	}
	if next := bot.nextDelay(errBotUnavailable); next != 5*time.Minute {
		t.Fatal("bot unavailability should back off for a long time", next)
	}
	if next := bot.nextDelay(errors.New("x")); next != time.Second {
		t.Fatal("first reconnect delay wrong", next)
	}
}

func TestHistoryPagesByTimeAndScope(t *testing.T) {
	h := newMessageHistory()
	target := sendTarget{groupID: "G10"}
	for i := 1; i <= 3; i++ {
		h.put(target, "m"+string(rune('0'+i)), "", core.MessageInfo{MessageID: "m" + string(rune('0'+i)), Time: int64(i * 10), RawMessage: "t"})
	}
	h.put(sendTarget{userID: "U"}, "p1", "", core.MessageInfo{MessageID: "p1", Time: 5})
	if rows := h.RecentMessages(core.ConversationScope("G10", ""), 2, 0); len(rows) != 2 || rows[0].MessageID != "m2" || rows[1].MessageID != "m3" {
		t.Fatal("latest page wrong", rows)
	}
	if rows := h.RecentMessages(core.ConversationScope("G10", ""), 10, 20); len(rows) != 1 || rows[0].MessageID != "m1" {
		t.Fatal("paging before a timestamp wrong", rows)
	}
	if rows := h.RecentMessages("u:U", 10, 0); len(rows) != 1 || rows[0].MessageID != "p1" {
		t.Fatal("scopes are not isolated", rows)
	}
	h.limit = 2
	h.put(target, "m9", "", core.MessageInfo{MessageID: "m9", Time: 90})
	if _, ok := h.get("m1"); ok {
		t.Fatal("oldest entry was not evicted")
	}
}

func TestAnchorExpiryAndDeduplication(t *testing.T) {
	anchors := newAnchorCache()
	anchors.observe("g:G", "U1", "old")
	anchors.byScope["g:G"].at = time.Now().Add(-2 * maxPassiveAge)
	if id, _ := anchors.next(sendTarget{groupID: "G"}, nil); id != "" {
		t.Fatal("expired anchor reused", id)
	}
	anchors.observe("g:G", "U1", "fresh")
	if id, seq := anchors.next(sendTarget{groupID: "G"}, nil); id != "fresh" || seq != 1 {
		t.Fatal("fresh anchor not used", id, seq)
	}
	anchors.retire(sendTarget{groupID: "G"}, "fresh")
	if id, _ := anchors.next(sendTarget{groupID: "G"}, nil); id != "" {
		t.Fatal("retired anchor reused", id)
	}
	seen := newRecentSet(2)
	if !seen.add("a") || seen.add("a") || !seen.add("b") {
		t.Fatal("deduplication set wrong")
	}
}

func TestNetworkFailureBecomesAnError(t *testing.T) {
	// 把接口地址指向一个没有服务监听的端口, 模拟断网或平台不可达。
	old := constant.APIDomain
	constant.APIDomain = "http://127.0.0.1:1"
	t.Cleanup(func() { constant.APIDomain = old })
	bot, err := New(Config{AppID: "APPID", Secret: "SECRET"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = bot.CallQQAPI(context.Background(), "get_bot_info", nil)
	// 请求可能被直接拒绝, 也可能在等待响应时中断; 两种情况都必须以错误返回, 而不是崩溃。
	if err == nil || !strings.Contains(err.Error(), "请求失败") && !strings.Contains(err.Error(), "未得到响应") {
		t.Fatal("network failure was not reported as an error", err)
	}
	if _, err := bot.SendMessageWithReceipt(context.Background(), "G10", "", []core.Segment{core.TextSegment("x")}); err == nil {
		t.Fatal("send reported success without a response")
	}
}

// groupMessage 构造 GROUP_MESSAGE_CREATE 帧。mentions 传空串表示整个键缺失。
func groupMessage(id, content, mentions, extra string) wsFrame {
	return wsFrame{T: eventGroupMessage, D: json.RawMessage(`{"id":"` + id +
		`","group_openid":"G10","author":{"id":"U2","member_openid":"M2","username":"小红"},"content":"` + content + `"` +
		mentions + extra + `}`)}
}

// TestMentionFlagCoversMissingEmptyAndForeignMentions 覆盖 mentions 的四种组合:
// 整键缺失 / 空数组 / 有他人 is_you=false / 有人 is_you=true。
func TestMentionFlagCoversMissingEmptyAndForeignMentions(t *testing.T) {
	bot, _ := newTestBot(t)
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	bot.dispatch(groupMessage("M1", "闲聊一", "", ""))
	bot.dispatch(groupMessage("M2", "闲聊二", `,"mentions":[]`, ""))
	bot.dispatch(groupMessage("M3", "<@M3> 闲聊三", `,"mentions":[{"id":"U3","member_openid":"M3","is_you":false}]`, ""))
	bot.dispatch(groupMessage("M4", "<@M9> 找我", `,"mentions":[{"id":"U9","member_openid":"M9","is_you":true}]`, ""))
	if len(got) != 4 {
		t.Fatalf("events=%d", len(got))
	}
	want := []bool{false, false, false, true}
	for i, ev := range got {
		if ev.Mentioned != want[i] {
			t.Fatalf("event %d mentioned=%v, want %v", i, ev.Mentioned, want[i])
		}
	}
	if got[2].RawMessage != "@成员 闲聊三" {
		t.Fatalf("foreign mention not restored: %q", got[2].RawMessage)
	}
	if got[3].RawMessage != "找我" {
		t.Fatalf("bot mention not dropped: %q", got[3].RawMessage)
	}
}

// TestFullGroupMessageStripsMentionsFromContent 断言 GROUP_MESSAGE_CREATE 正文剥完的
// 完整字符串相等(含空格), 而不是只做包含匹配。
func TestFullGroupMessageStripsMentionsFromContent(t *testing.T) {
	bot, _ := newTestBot(t)
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	cases := []struct {
		id, content, mentions, want string
	}{
		{"M1", "<@M3> 看看这个", `,"mentions":[{"id":"U3","member_openid":"M3","username":"成员三"}]`, "@成员三 看看这个"},
		{"M2", "<@BOT> 在吗", `,"mentions":[{"id":"U9","member_openid":"BOT","member_nickname":"小炎","is_you":true}]`, "在吗"},
		{"M3", "<@ZZZ> 你好", `,"mentions":[]`, "你好"},
		{"M4", "<@BOT>  <@M3> hi", `,"mentions":[{"id":"U9","member_openid":"BOT","is_you":true},{"id":"U3","member_openid":"M3","username":"成员三"}]`, "@成员三 hi"},
		{"M5", "前 <@ZZZ> 后", "", "前 后"},
	}
	for _, tc := range cases {
		bot.dispatch(groupMessage(tc.id, tc.content, tc.mentions, ""))
	}
	if len(got) != len(cases) {
		t.Fatalf("events=%d", len(got))
	}
	for i, tc := range cases {
		if ev := got[i]; ev.RawMessage != tc.want {
			t.Fatalf("%s raw=%q, want %q", tc.id, ev.RawMessage, tc.want)
		}
	}
	// 指向机器人自己的 @ 必须整块消失, 不能以 at 段形式留给模型。
	for _, seg := range got[1].Message {
		if seg.Type == "at" {
			t.Fatalf("bot mention leaked as an at segment: %+v", got[1].Message)
		}
	}
	if text := got[1].Text(); text != "在吗" {
		t.Fatalf("text segments lost content: %q", text)
	}
	// 未知 openid 也不能以 at 段形式出现(裸 openid 不许交给模型)。
	for _, seg := range got[2].Message {
		if seg.Type == "at" {
			t.Fatalf("unknown openid leaked as an at segment: %+v", got[2].Message)
		}
	}
	// 他人 @ 还原成 at 段, 记录用户标识与昵称。
	segs := got[0].Message
	if len(segs) != 2 || segs[0].Type != "at" || segs[0].Data["qq"] != "U3" || segs[0].Data["name"] != "成员三" {
		t.Fatalf("known mention not restored: %+v", segs)
	}
	if segs[1].Type != "text" || segs[1].Data["text"] != " 看看这个" {
		t.Fatalf("text after mention changed: %+v", segs)
	}
}

// TestFullGroupMessageWithoutContentIsIgnored: 剥完只剩空白且没有附件时不建 turn。
func TestFullGroupMessageWithoutContentIsIgnored(t *testing.T) {
	bot, _ := newTestBot(t)
	var got []*core.Event
	bot.SetEventHandler(func(ev *core.Event) { got = append(got, ev) })
	bot.dispatch(groupMessage("M1", "<@BOT> ", `,"mentions":[{"id":"U9","member_openid":"BOT","is_you":true}]`, ""))
	if len(got) != 0 {
		t.Fatalf("empty mention-only message created a turn: %d", len(got))
	}
	// 有附件时正文为空也要保留这条消息。
	bot.dispatch(groupMessage("M2", "<@BOT>", `,"mentions":[{"id":"U9","member_openid":"BOT","is_you":true}]`,
		`,"attachments":[{"url":"https://example.com/a.png","content_type":"image/png","filename":"a.png"}]`))
	if len(got) != 1 || got[0].RawMessage != "" || !got[0].HasImage() {
		t.Fatalf("attachment-only message lost: %+v", got)
	}
}
