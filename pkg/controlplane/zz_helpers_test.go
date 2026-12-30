package controlplane

// Helpers of retired unit tests that the remaining boundary tests of this package still use.

import (
	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"regexp"
)

func expectTenantGUC(mock sqlmock.Sqlmock, tenantID string) {
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config($1, $2, true)")).
		WithArgs("app.tenant_id", tenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
}
