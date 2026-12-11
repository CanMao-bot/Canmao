package ai

import "strings"

// 工具结果前缀是程序对外的稳定契约：goal 判定靠它区分“执行失败”和
// “被权限/审批拒绝”，后者不能算验收失败，只能算无法判定。
//
// 这些字符串由 executeTool 产出；集中在这里，避免判定逻辑抄一份前缀。
const (
	toolFailurePrefix       = "工具执行失败: "
	toolNoPermissionPrefix  = "无权执行工具: "
	toolDeniedPrefix        = "操作被拒绝: "
	toolCanceledPrefix      = "操作已取消: "
	toolApprovalErrorPrefix = "审批出错: "
	toolArgErrorPrefix      = "工具参数无效: "
	toolUnknownPrefix       = "未知工具: "
	toolPanicPrefix         = "工具执行异常"
)

// toolResultDenied 判断工具结果是否是“被拦下/无法判定”，而不是“执行失败”。
// goal 遇到这类结果必须报无法判定，不能当作验收未通过继续空转。
func toolResultDenied(result string) bool {
	for _, prefix := range []string{
		toolNoPermissionPrefix, toolDeniedPrefix, toolCanceledPrefix,
		toolApprovalErrorPrefix, toolArgErrorPrefix, toolUnknownPrefix, toolPanicPrefix,
	} {
		if strings.HasPrefix(result, prefix) {
			return true
		}
	}
	return false
}