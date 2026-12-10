package store

import (
	"database/sql"
	"time"
)

// nowUnix 临时禁用判断统一走 unix 秒：disabled_until 与它比较，0 表示永不禁用。
func nowUnix() int64 { return time.Now().UTC().Unix() }

func nullI64(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}

func nullInt(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}
