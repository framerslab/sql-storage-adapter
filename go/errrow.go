package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
)

type errDriver struct{}

func (errDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("storage: internal error driver")
}

type errConnector struct {
	err error
}

func (c errConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, c.err
}

func (c errConnector) Driver() driver.Driver {
	return errDriver{}
}

// ErrorRow returns a *sql.Row whose Err and Scan methods report err without
// acquiring a connection from any database pool.
func ErrorRow(err error) *sql.Row {
	if err == nil {
		err = errors.New("storage: unknown query error")
	}
	db := sql.OpenDB(errConnector{err: err})
	row := db.QueryRowContext(context.Background(), "")
	_ = db.Close()
	return row
}
