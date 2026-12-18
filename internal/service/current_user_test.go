package service

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestFirstArenaProfile(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		cols := []string{"uid", "level", "experience", "rank_score", "wins_count", "created_at", "updated_at"}
		lookup := "SELECT uid, level, experience, rank_score, wins_count, created_at, updated_at FROM users WHERE uid = . AND deleted_at IS NULL"
		mock.ExpectQuery(lookup).WithArgs(7).WillReturnRows(sqlmock.NewRows(cols))
		mock.ExpectExec("INSERT IGNORE INTO users").WithArgs(7).WillReturnResult(sqlmock.NewResult(0, 0))
		rows := sqlmock.NewRows(cols)
		if !deleted {
			rows.AddRow(7, 1, 0, 0, 0, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z")
		}
		mock.ExpectQuery(lookup).WithArgs(7).WillReturnRows(rows)
		u, err := NewUserService(db).GetMe(t.Context(), 7)
		if deleted && err != errNoPlayer || !deleted && (err != nil || u.UID != 7) {
			t.Fatal(err)
		}
		if err = mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}
