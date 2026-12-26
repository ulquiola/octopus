package migrate

import (
	"fmt"

	"github.com/bestruirui/octopus/internal/model"
	"gorm.io/gorm"
)

func init() {
	RegisterBeforeAutoMigration(Migration{
		Version: 14,
		Up:      migrateChannelSyncProtocols,
	})
}

// migrateChannelSyncProtocols 为渠道增加同步协议范围列, 默认 0 表示不限制, 存量渠道行为不变。
func migrateChannelSyncProtocols(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("db is nil")
	}
	if db.Migrator().HasTable("channels") && !hasPhysicalColumn(db, "channels", "sync_protocols") {
		if err := db.Migrator().AddColumn(&model.Channel{}, "SyncProtocols"); err != nil {
			return fmt.Errorf("failed to add channels.sync_protocols: %w", err)
		}
		if err := db.Table("channels").Where("sync_protocols IS NULL").Update("sync_protocols", 0).Error; err != nil {
			return fmt.Errorf("failed to backfill channels.sync_protocols: %w", err)
		}
	}
	return nil
}
