package core

// QQAction 是一条平台原生接口的描述。适配层按清单执行, AI 工具按同一份清单
// 搜索与说明参数, 保证「可查询」与「可调用」始终一致。
type QQAction struct {
	Name        string    `json:"action"`
	Summary     string    `json:"summary"`
	Description string    `json:"description"`
	Tags        []string  `json:"tags"`
	Method      string    `json:"method"`
	Path        string    `json:"path"`             // 路径模板, {名称} 为路径参数
	Mutating    bool      `json:"mutating"`         // 是否改变平台状态
	Params      []QQParam `json:"params,omitempty"` // 调用参数; 路径参数填入路径, 其余进请求体或查询串
}

// QQParam 是接口参数。Type 为 string / integer / boolean / object。
type QQParam struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
}

var (
	groupIDParam   = QQParam{"group_id", "string", true, "路径参数: 群的 openid"}
	memberIDParam  = QQParam{"user_id", "string", true, "路径参数: 群成员的 openid"}
	privateIDParam = QQParam{"user_id", "string", true, "路径参数: 用户的 openid"}
	messageIDParam = QQParam{"message_id", "string", true, "路径参数: 消息 ID"}
	cursorParam    = QQParam{"cursor", "string", false, "分页游标, 首次留空, 之后传上次的 next_cursor"}
)

func query(name, path, summary string, params ...QQParam) QQAction {
	return QQAction{Name: name, Method: "GET", Path: path, Summary: summary, Description: summary, Tags: []string{"查询"}, Params: params}
}

func mutate(name, method, path, summary string, params ...QQParam) QQAction {
	return QQAction{Name: name, Method: method, Path: path, Summary: summary, Description: summary, Tags: []string{"操作"}, Mutating: true, Params: params}
}

var sendParams = []QQParam{
	{"content", "string", false, "文本内容"},
	{"msg_type", "integer", false, "0 文本(默认), 2 markdown, 7 富媒体"},
	{"markdown", "object", false, "官方 markdown 对象, 与 content 互斥"},
	{"keyboard", "object", false, "按钮键盘, 结构必须是 content.row_btns[].btns[]; 旧写法 content.rows[].buttons[] 会被平台拒绝(40011000)"},
	{"media", "object", false, "官方富媒体对象, 含上传得到的 file_info"},
}

var uploadParams = []QQParam{
	{"file_type", "integer", true, "1 图片, 2 视频, 3 语音, 4 文件"},
	{"url", "string", false, "资源的 http(s) 地址, 由平台下载"},
	{"file_data", "string", false, "文件的 base64 内容, 不超过 5MB"},
	{"file_name", "string", false, "文件名, 二进制上传时必填"},
}

// QQActions 是平台开放给机器人的群聊、单聊相关接口。
// 部分接口只对获得平台授权(白名单)的机器人开放, 未授权时返回错误码 11253。
var QQActions = []QQAction{
	query("get_bot_info", "/users/@me", "获取机器人详情(id、用户名、头像)"),
	query("get_group_info", "/v2/groups/{group_openid}/info", "获取群基本信息(群名、简介、成员人数)。可能需要平台授权", groupIDParam),
	query("get_bot_group_state", "/v2/groups/{group_openid}/bot_state", "获取机器人在群内的状态(身份、入群时间、消息接收设置、是否允许主动消息)", groupIDParam),
	query("get_group_member_list", "/v2/groups/{group_openid}/members", "获取群成员列表(昵称、身份、入群时间), 每页 30 条。可能需要平台授权", groupIDParam, cursorParam),
	query("get_group_member_info", "/v2/groups/{group_openid}/members/{member_openid}", "获取指定群成员信息。可能需要平台授权", groupIDParam, memberIDParam),
	query("get_group_mute_status", "/v2/groups/{group_openid}/restrict_chat_setting", "查询群禁言状态(全员禁言规则与禁言中的成员)。机器人需为群管理员", groupIDParam),
	query("get_group_join_request_list", "/v2/groups/{group_openid}/join_request_list", "拉取入群申请列表。机器人需为群管理员",
		groupIDParam, cursorParam, QQParam{"limit", "integer", false, "每页数量, 默认 20, 最大 50"}),
	query("get_group_blacklist", "/v2/groups/{group_openid}/member_blacklist", "查询群黑名单。可能需要平台授权",
		groupIDParam, cursorParam, QQParam{"limit", "integer", false, "每页数量, 最大 100"}),
	query("get_user_info", "/v2/users/{user_openid}/info", "获取用户信息(昵称、头像、是否允许主动消息)。需要与机器人为好友关系", privateIDParam),

	mutate("set_group_ban", "POST", "/v2/groups/{group_openid}/restrict_chat_setting", "设置群成员禁言。机器人需为群管理员, 只能操作普通成员, 最长 30 天",
		groupIDParam, memberIDParam, QQParam{"duration", "integer", true, "禁言秒数, 0 表示解除禁言"}),
	mutate("set_group_kick", "POST", "/v2/groups/{group_openid}/batch_remove_members", "移出群成员。需要群主为机器人开启「移除群成员」权限", groupIDParam, memberIDParam),
	mutate("set_group_add_request", "POST", "/v2/groups/{group_openid}/approval_join_request/{member_openid}", "审批入群申请。机器人需为群管理员",
		QQParam{"flag", "string", true, "申请标识, 取自入群申请事件"}, QQParam{"approve", "boolean", true, "true 通过, false 拒绝"},
		QQParam{"reason", "string", false, "拒绝理由"}),
	mutate("set_group_blacklist", "POST", "/v2/groups/{group_openid}/member_blacklist", "加入或移出群黑名单。可能需要平台授权",
		groupIDParam, QQParam{"op", "string", true, "add 加入, del 移出"}, QQParam{"user_ids", "object", true, "成员 openid 数组, 单次最多 20 个"}),
	mutate("send_group_message", "POST", "/v2/groups/{group_openid}/messages", "向群发送消息", append([]QQParam{groupIDParam}, sendParams...)...),
	mutate("send_private_message", "POST", "/v2/users/{user_openid}/messages", "向用户发送单聊消息。需要用户未关闭主动消息", append([]QQParam{privateIDParam}, sendParams...)...),
	mutate("delete_group_message", "DELETE", "/v2/groups/{group_openid}/messages/{message_id}", "撤回群消息。发送超过 2 分钟的不可撤回; 撤回普通成员的消息需机器人为群管理员",
		groupIDParam, messageIDParam),
	mutate("delete_private_message", "DELETE", "/v2/users/{user_openid}/messages/{message_id}", "撤回单聊消息。发送超过 2 分钟的不可撤回", privateIDParam, messageIDParam),
	mutate("upload_group_file", "POST", "/v2/groups/{group_openid}/files", "向群上传富媒体(图片、语音、视频、文件), 返回 file_info。可能需要平台授权", append([]QQParam{groupIDParam}, uploadParams...)...),
	mutate("upload_private_file", "POST", "/v2/users/{user_openid}/files", "向单聊上传富媒体(图片、语音、视频、文件), 返回 file_info。需要好友关系", append([]QQParam{privateIDParam}, uploadParams...)...),
}

// Every catalog entry must carry a request path; an empty path would send the
// request to the API root.
func init() {
	for _, action := range QQActions {
		if action.Path == "" {
			panic("qq action without path: " + action.Name)
		}
	}
}

var qqActionIndex = func() map[string]QQAction {
	index := make(map[string]QQAction, len(QQActions))
	for _, action := range QQActions {
		index[action.Name] = action
	}
	return index
}()

// QQActionByName 按名称查找接口; 名称区分大小写。
func QQActionByName(name string) (QQAction, bool) {
	action, ok := qqActionIndex[name]
	return action, ok
}
