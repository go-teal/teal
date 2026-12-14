package drivers

import (
	"database/sql"
	"errors"
)

func (d *MySQLDBEngine) SimpleTest(sqlQuery string) (string, error) {
	var count sql.NullString
	err := d.db.QueryRow(sqlQuery).Scan(&count)

	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	return count.String, err
}
