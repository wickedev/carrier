package cp

import "strconv"

// Rebind converts a query written with `?` placeholders into the dialect's
// native placeholder style: a no-op for SQLite, `$1 $2 …` for Postgres (the
// pgx stdlib driver only accepts $n). It is a plain byte scan — it does not
// parse SQL — so queries must not contain a literal '?' inside string
// literals; the control-plane's hand-written queries never do.
func (d *DB) Rebind(q string) string {
	if d.dialect != DialectPostgres {
		return q
	}
	buf := make([]byte, 0, len(q)+8)
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] != '?' {
			buf = append(buf, q[i])
			continue
		}
		n++
		buf = append(buf, '$')
		buf = strconv.AppendInt(buf, int64(n), 10)
	}
	return string(buf)
}
