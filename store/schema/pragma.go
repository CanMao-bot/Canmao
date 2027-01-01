package schema

import (
	"database/sql"
	"strconv"
)

// BusyTimeoutMS 是写锁被占用时 SQLite 的等待上限。取 5s 与 community store
// 既有取值一致：同库多实例（systemd 起了两份、或者手工跑测试）时，一次提交
// 通常只占用写锁几十毫秒，5s 足以覆盖磁盘抖动的尾延迟而不会无限挂住。
const BusyTimeoutMS = 5000

// EnableWAL 把连接切到 WAL 日志模式并设置写锁等待上限。
//
// 为什么这样做（B5 实测，机器为 Windows + 单块 SSD）：
// 回滚日志模式下每次提交要新建又删除 journal 文件并做 2~3 次 fsync，
// 本机单次步骤登记（BeginStep+UpdateStep）的服务时间是 13.0ms；切到 WAL
// 后同样的提交只要 3.3ms，而 synchronous 保持默认的 FULL(2) —— 没有放松
// 掉电持久性，只是省掉了 journal 文件的创建/删除与多余 fsync。
//
// 两个 PRAGMA 的性质不同，这一点很关键：
//   - journal_mode 是写进数据库文件的持久设置，设一次就一直有效；
//   - busy_timeout 是**每连接**设置，只对执行它的那条连接生效。
//
// 本仓库的 store 都 SetMaxOpenConns(1)，所以这里设置的就是连接池里唯一那条
// 连接，效果等价于全局。若将来放开连接数，必须改成在 DSN 里带
// _pragma=busy_timeout(...)（modernc/sqlite 支持），否则新开的连接会退回 0
// （写锁被占时立即返回 SQLITE_BUSY 而不是等待）。
func EnableWAL(db *sql.DB) error {
	for _, q := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA busy_timeout=` + strconv.Itoa(BusyTimeoutMS),
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}
