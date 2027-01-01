package store

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git-event-hub/internal/config"
)

// Machine is a computer that connected to the event stream. MachineID is the
// caller's stable id; it holds no "/". It only names the queue.
type Machine struct {
	MachineID  string
	Name       string
	LastSeenAt time.Time
}

type machineRow struct {
	ID         int64 `gorm:"primaryKey;autoIncrement"`
	MachineID  string
	Name       string
	LastSeenAt int64
	CreatedAt  int64 `gorm:"autoCreateTime:false"`
}

func (machineRow) TableName() string { return "machines" }

// SaveMachine creates the machine, or replaces the name of the one with the
// same id, and marks it as seen now.
//
// A new machine starts with an empty queue. Rows can already exist under its
// key: a webhook that was in work while the machine was removed stores them,
// and so does a rollback of the hub, which drops the machines and keeps the
// outbox.
func (s *Store) SaveMachine(ctx context.Context, machineID, name string) error {
	now := s.now().UnixMilli()
	row := machineRow{MachineID: machineID, Name: name, LastSeenAt: now, CreatedAt: now}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return tx.Model(&machineRow{}).Where("machine_id = ?", machineID).
				Updates(map[string]any{"name": name, "last_seen_at": now}).Error
		}
		return tx.Where("sink_key = ?", config.MachineKey(machineID)).Delete(&outboxRow{}).Error
	})
}

// LoadMachines returns every machine, oldest first.
func (s *Store) LoadMachines(ctx context.Context) ([]Machine, error) {
	var rows []machineRow
	if err := s.db.WithContext(ctx).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]Machine, len(rows))
	for i, r := range rows {
		out[i] = Machine{MachineID: r.MachineID, Name: r.Name, LastSeenAt: time.UnixMilli(r.LastSeenAt)}
	}
	return out, nil
}

// TouchMachines marks the machines as seen now.
func (s *Store) TouchMachines(ctx context.Context, machineIDs []string) error {
	if len(machineIDs) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Model(&machineRow{}).Where("machine_id IN ?", machineIDs).
		Update("last_seen_at", s.now().UnixMilli()).Error
}

// DeleteMachinesNotSeenSince removes the machines that were last seen before
// cutoff, with every outbox row of their queues, and returns their ids.
func (s *Store) DeleteMachinesNotSeenSince(ctx context.Context, cutoff time.Time) ([]string, error) {
	var ids []string
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&machineRow{}).Where("last_seen_at < ?", cutoff.UnixMilli()).Order("id").Pluck("machine_id", &ids).Error; err != nil || len(ids) == 0 {
			return err
		}
		keys := make([]string, len(ids))
		for i, id := range ids {
			keys[i] = config.MachineKey(id)
		}
		if err := tx.Where("sink_key IN ?", keys).Delete(&outboxRow{}).Error; err != nil {
			return err
		}
		return tx.Where("machine_id IN ?", ids).Delete(&machineRow{}).Error
	})
	return ids, err
}
