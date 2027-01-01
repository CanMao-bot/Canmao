package autonote

import (
	"context"
	"fmt"

	"gobot/store/memfile"
)

// Search 在指定作用域内检索笔记。
//
// 隔离有两层：物理上每个作用域一个独立 memfile 根（群 A/群 B/私聊的 daily
// 目录互相不可见）；逻辑上再带 Filter.Scopes 过滤一次，万一将来有人把多个
// 作用域放进同一个根，也不会串味。
func (s *Service) Search(ctx context.Context, scope Scope, query string, limit int) ([]memfile.Hit, error) {
	if !scope.Valid() {
		return nil, fmt.Errorf("缺少会话作用域，拒绝跨作用域检索")
	}
	if limit <= 0 {
		limit = 5
	}
	fs, err := s.fsFor(scope.Key())
	if err != nil {
		return nil, err
	}
	return fs.Search(ctx, query, memfile.SearchOptions{
		Filter:     memfile.Filter{Scopes: []string{scope.Key()}},
		MaxResults: limit,
	})
}
