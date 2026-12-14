package drivers

import (
	"database/sql"
	"errors"
	"fmt"
)

func (d *ClickHouseDBEngine) SimpleTest(sqlQuery string) (string, error) {
	var count any
	err := d.db.QueryRow(sqlQuery).Scan(&count)

	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if count == nil {
		return "", nil
	}
	return fmt.Sprint(derefAny(count)), nil
}
