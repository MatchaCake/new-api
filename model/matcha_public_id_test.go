package model

import (
	"os"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// forEachMatchaTestDB runs fn on a multi-connection SQLite file and, when
// MATCHA_TEST_POSTGRES_DSN / MATCHA_TEST_MYSQL_DSN point at throwaway servers,
// on those too. The tables start out empty.
func forEachMatchaTestDB(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	tables := []any{&User{}, &TopUp{}, &Log{}, &SubscriptionOrder{}, &MatchaWalletTransfer{}, &MatchaPublicId{},
		&MatchaWalletTip{}, &Redemption{}, &Checkin{}, &MatchaTrialPackOrder{}, &SubscriptionPlan{}, &UserSubscription{}}
	run := func(name string, dbType common.DatabaseType, open func(t *testing.T) *gorm.DB) {
		t.Run(name, func(t *testing.T) {
			db := open(t)
			withWalletTransferDB(t, db, dbType)
			// Migrating twice must be a no-op the second time.
			for range 2 {
				require.NoError(t, db.AutoMigrate(tables...))
			}
			for _, table := range tables {
				require.NoError(t, db.Unscoped().Where("1 = 1").Delete(table).Error)
			}
			fn(t)
		})
	}
	server := func(env string, dialect func(dsn string) gorm.Dialector) func(t *testing.T) *gorm.DB {
		return func(t *testing.T) *gorm.DB {
			dsn := os.Getenv(env)
			if dsn == "" {
				t.Skip(env + " not set")
			}
			db, err := gorm.Open(dialect(dsn), &gorm.Config{TranslateError: true, Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(32)
			t.Cleanup(func() { _ = sqlDB.Close() })
			return db
		}
	}
	run("sqlite", common.DatabaseTypeSQLite, openWalletTransferFileSQLite)
	run("postgres", common.DatabaseTypePostgreSQL, server("MATCHA_TEST_POSTGRES_DSN", postgres.Open))
	run("mysql", common.DatabaseTypeMySQL, server("MATCHA_TEST_MYSQL_DSN", mysql.Open))
}

func TestMatchaPublicIdIsStableAndUniqueOnEveryDatabase(t *testing.T) {
	forEachMatchaTestDB(t, func(t *testing.T) {
		u, v := createReserveTestUser(t, 0), createReserveTestUser(t, 0)
		var wg sync.WaitGroup
		ids := make([]string, 24)
		for i := range ids {
			wg.Go(func() {
				id, err := EnsureMatchaPublicId(u.Id)
				assert.NoError(t, err)
				ids[i] = id
			})
		}
		wg.Wait()
		require.Regexp(t, `^au_[a-z2-7]{16}$`, ids[0])
		for _, id := range ids {
			assert.Equal(t, ids[0], id, "concurrent first uses agree on one number")
		}
		other, err := EnsureMatchaPublicId(v.Id)
		require.NoError(t, err)
		assert.NotEqual(t, ids[0], other)
		_, err = EnsureMatchaPublicId(0)
		assert.Error(t, err)
	})
}

func TestMatchaAccountStatesOnEveryDatabase(t *testing.T) {
	forEachMatchaTestDB(t, func(t *testing.T) {
		number := func(user User) string {
			id, err := EnsureMatchaPublicId(user.Id)
			require.NoError(t, err)
			return id
		}
		active, disabled, deleted, erased := createReserveTestUser(t, 0), createReserveTestUser(t, 0), createReserveTestUser(t, 0), createReserveTestUser(t, 0)
		want := map[string]string{
			number(active): MatchaAccountActive, number(disabled): MatchaAccountDisabled,
			number(deleted): MatchaAccountDeleted, number(erased): MatchaAccountDeleted,
			"au_aaaaaaaaaaaaaaaa": MatchaAccountUnknown,
		}
		require.NoError(t, DB.Model(&User{}).Where("id = ?", disabled.Id).Update("status", common.UserStatusDisabled).Error)
		require.NoError(t, DB.Delete(&User{}, deleted.Id).Error)
		require.NoError(t, DB.Unscoped().Delete(&User{}, erased.Id).Error)
		var ids []string
		for id := range want {
			ids = append(ids, id, id)
		}
		states, err := MatchaAccountStates(ids)
		require.NoError(t, err)
		assert.Equal(t, want, states)
	})
}
