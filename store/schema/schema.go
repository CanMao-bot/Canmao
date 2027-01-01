// Package schema 提供 SQLite 存储的增量表结构迁移。
package schema

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// columnTypes 返回表各列的声明类型(大写); 表不存在时返回空映射。
func columnTypes(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, table string) (map[string]string, error) {
	rows, err := q.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]string{}
	for rows.Next() {
		var id, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&id, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = strings.ToUpper(strings.TrimSpace(typ))
	}
	return cols, rows.Err()
}

// NonTextColumns 返回 table 中声明类型不是 TEXT 的列。表不存在时返回空。
func NonTextColumns(db *sql.DB, table string, columns ...string) ([]string, error) {
	cols, err := columnTypes(db, table)
	if err != nil || len(cols) == 0 {
		return nil, err
	}
	var found []string
	for _, name := range columns {
		if typ, ok := cols[name]; ok && typ != "TEXT" {
			found = append(found, name)
		}
	}
	return found, nil
}

// BlankZeros 把文本标识列中表示"无"的 "0" 改为空串。整数列改为文本后, 旧表的
// 默认值 0 会变成文本 "0", 与代码中用空串表示"没有群/没有用户"的约定不一致。
// 表或列不存在时不做任何事; 可以重复执行。
func BlankZeros(db *sql.DB, table string, columns ...string) error {
	cols, err := columnTypes(db, table)
	if err != nil || len(cols) == 0 {
		return err
	}
	for _, name := range columns {
		if _, ok := cols[name]; !ok {
			continue
		}
		quoted := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		if _, err := db.Exec(`UPDATE ` + table + ` SET ` + quoted + `='' WHERE ` + quoted + `='0'`); err != nil {
			return fmt.Errorf("迁移表 %s 的空标识: %w", table, err)
		}
	}
	return nil
}

// Rebuild 按 createSQL(CREATE TABLE IF NOT EXISTS 形式)重建 table, 并按列名复制原有数据。
// 标识列由整数改为文本时必须重建表: SQLite 不允许修改列类型, 且整数主键列无法保存文本。
// 旧表上的索引随表删除, 调用方需在建表语句之后重新执行 CREATE INDEX IF NOT EXISTS。
func Rebuild(db *sql.DB, table, createSQL string) error {
	target := "CREATE TABLE IF NOT EXISTS " + table
	if !strings.Contains(createSQL, target) {
		return fmt.Errorf("建表语句与表名不匹配: %s", table)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old, err := columnTypes(tx, table)
	if err != nil {
		return err
	}
	if len(old) == 0 {
		return tx.Commit()
	}
	tmp := table + "__rebuild"
	if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + tmp); err != nil {
		return err
	}
	if _, err := tx.Exec(strings.Replace(createSQL, target, "CREATE TABLE "+tmp, 1)); err != nil {
		return fmt.Errorf("重建表 %s: %w", table, err)
	}
	fresh, err := columnTypes(tx, tmp)
	if err != nil {
		return err
	}
	var common []string
	for name := range fresh {
		if _, ok := old[name]; ok {
			common = append(common, name)
		}
	}
	sort.Strings(common)
	if len(common) > 0 {
		quoted := make([]string, len(common))
		for i, name := range common {
			quoted[i] = `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		}
		list := strings.Join(quoted, ",")
		if _, err := tx.Exec(`INSERT INTO ` + tmp + ` (` + list + `) SELECT ` + list + ` FROM ` + table); err != nil {
			return fmt.Errorf("迁移表 %s 的数据: %w", table, err)
		}
	}
	if _, err := tx.Exec(`DROP TABLE ` + table); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE ` + tmp + ` RENAME TO ` + table); err != nil {
		return err
	}
	return tx.Commit()
}
