package opentrace

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"hash/fnv"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// RecordQuery attaches one database query to the request or job in ctx. Use
// it from your database library's hook (a pgx QueryTracer, a GORM callback)
// when you do not go through OpenDB. Literal values are stripped from the SQL
// before it leaves the process.
func RecordQuery(ctx context.Context, query string, duration time.Duration, err error) {
	info := infoFrom(ctx)
	if info == nil {
		return
	}
	normalized := normalizeSQL(query)
	fp := fingerprintSQL(normalized)
	ms := float64(duration.Microseconds()) / 1000
	q := map[string]any{
		"raw_sql":     normalized,
		"duration_ms": round2(ms),
		"fingerprint": fp,
	}
	if table := sqlTable(normalized); table != "" {
		q["table"] = table
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, driver.ErrSkip) {
		q["error"] = err.Error()
	}
	info.addQuery(q, fp, ms)
}

// normalizeSQL collapses whitespace and replaces string and numeric literals
// with ?, so the text is safe to ship and identical shapes compare equal.
func normalizeSQL(query string) string {
	var b strings.Builder
	b.Grow(len(query))
	space := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		switch {
		case ch == '\'':
			j := i + 1
			for j < len(query) {
				if query[j] == '\'' {
					if j+1 < len(query) && query[j+1] == '\'' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			b.WriteByte('?')
			i = j
			space = false
		case ch >= '0' && ch <= '9' && !prevIsIdent(query, i):
			for i+1 < len(query) && (query[i+1] >= '0' && query[i+1] <= '9' || query[i+1] == '.') {
				i++
			}
			b.WriteByte('?')
			space = false
		case unicode.IsSpace(rune(ch)):
			if !space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = true
		default:
			b.WriteByte(ch)
			space = false
		}
	}
	return strings.TrimSpace(b.String())
}

func prevIsIdent(s string, i int) bool {
	if i == 0 {
		return false
	}
	p := s[i-1]
	return p == '_' || p == '$' || p >= 'a' && p <= 'z' || p >= 'A' && p <= 'Z' || p >= '0' && p <= '9'
}

func fingerprintSQL(normalized string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(normalized)))
	return strconv.FormatUint(h.Sum64(), 16)
}

// sqlTable returns the first table named after FROM, INTO, UPDATE or JOIN.
func sqlTable(normalized string) string {
	fields := strings.Fields(normalized)
	for i := 0; i+1 < len(fields); i++ {
		switch strings.ToUpper(fields[i]) {
		case "FROM", "INTO", "UPDATE", "JOIN":
			t := strings.Trim(fields[i+1], "`\"();,")
			if t != "" && t != "?" && !strings.EqualFold(t, "SELECT") {
				return t
			}
		}
	}
	return ""
}

// OpenDB opens a *sql.DB whose queries are recorded on the request or job in
// their context. Use it in place of sql.Open:
//
//	db, err := opentrace.OpenDB("pgx", os.Getenv("DATABASE_URL"))
//
// Only the ...Context methods (QueryContext, ExecContext) carry a request
// context; plain Query and Exec run untracked.
func OpenDB(driverName, dsn string) (*sql.DB, error) {
	probe, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	drv := probe.Driver()
	_ = probe.Close()
	return sql.OpenDB(&tracedConnector{drv: drv, dsn: dsn}), nil
}

type tracedConnector struct {
	drv driver.Driver
	dsn string
}

func (t *tracedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	var (
		conn driver.Conn
		err  error
	)
	if dc, ok := t.drv.(driver.DriverContext); ok {
		var connector driver.Connector
		if connector, err = dc.OpenConnector(t.dsn); err != nil {
			return nil, err
		}
		conn, err = connector.Connect(ctx)
	} else {
		conn, err = t.drv.Open(t.dsn)
	}
	if err != nil {
		return nil, err
	}
	return &tracedConn{Conn: conn}, nil
}

func (t *tracedConnector) Driver() driver.Driver { return t.drv }

// tracedConn forwards every optional driver interface the wrapped connection
// implements and returns driver.ErrSkip for the rest, which makes database/sql
// fall back to the prepared-statement path exactly as it would unwrapped.
type tracedConn struct {
	driver.Conn
}

func (c *tracedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	rows, err := q.QueryContext(ctx, query, args)
	if !errors.Is(err, driver.ErrSkip) {
		RecordQuery(ctx, query, time.Since(start), err)
	}
	return rows, err
}

func (c *tracedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	start := time.Now()
	res, err := e.ExecContext(ctx, query, args)
	if !errors.Is(err, driver.ErrSkip) {
		RecordQuery(ctx, query, time.Since(start), err)
	}
	return res, err
}

func (c *tracedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var (
		stmt driver.Stmt
		err  error
	)
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		stmt, err = p.PrepareContext(ctx, query)
	} else {
		stmt, err = c.Conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &tracedStmt{Stmt: stmt, conn: c.Conn, query: query}, nil
}

func (c *tracedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.Conn.Begin() //nolint:staticcheck // fallback for drivers without BeginTx
}

func (c *tracedConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *tracedConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *tracedConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *tracedConn) CheckNamedValue(nv *driver.NamedValue) error {
	if n, ok := c.Conn.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type tracedStmt struct {
	driver.Stmt
	conn  driver.Conn
	query string
}

func (s *tracedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	var (
		rows driver.Rows
		err  error
	)
	if q, ok := s.Stmt.(driver.StmtQueryContext); ok {
		rows, err = q.QueryContext(ctx, args)
	} else {
		var values []driver.Value
		if values, err = namedToValues(args); err == nil {
			rows, err = s.Stmt.Query(values) //nolint:staticcheck // fallback for old drivers
		}
	}
	RecordQuery(ctx, s.query, time.Since(start), err)
	return rows, err
}

func (s *tracedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	var (
		res driver.Result
		err error
	)
	if e, ok := s.Stmt.(driver.StmtExecContext); ok {
		res, err = e.ExecContext(ctx, args)
	} else {
		var values []driver.Value
		if values, err = namedToValues(args); err == nil {
			res, err = s.Stmt.Exec(values) //nolint:staticcheck // fallback for old drivers
		}
	}
	RecordQuery(ctx, s.query, time.Since(start), err)
	return res, err
}

func (s *tracedStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if n, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(nv)
	}
	if n, ok := s.conn.(driver.NamedValueChecker); ok {
		return n.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func namedToValues(args []driver.NamedValue) ([]driver.Value, error) {
	values := make([]driver.Value, len(args))
	for i, a := range args {
		if a.Name != "" {
			return nil, errors.New("opentrace: driver does not support named parameters")
		}
		values[i] = a.Value
	}
	return values, nil
}
