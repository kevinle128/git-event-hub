package store

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git-event-hub/internal/config"
)

// Consumer is a system that subscribed through the API. It receives every
// event of its providers and kinds, whoever opened the pull request. Name is
// the caller's stable name; it holds no "/".
type Consumer struct {
	ID        int64
	Name      string
	URL       string
	Secret    string
	Kinds     []string
	Providers []string
	CreatedAt time.Time
	UpdatedAt time.Time
}

type consumerRow struct {
	ID        int64 `gorm:"primaryKey;autoIncrement"`
	Consumer  string
	URL       string
	Secret    string
	Kinds     string
	Providers string
	CreatedAt int64 `gorm:"autoCreateTime:false"`
	UpdatedAt int64 `gorm:"autoUpdateTime:false"`
}

func (consumerRow) TableName() string { return "consumer_subscriptions" }

func (r consumerRow) consumer() (Consumer, error) {
	c := Consumer{
		ID: r.ID, Name: r.Consumer, URL: r.URL, Secret: r.Secret,
		CreatedAt: time.UnixMilli(r.CreatedAt), UpdatedAt: time.UnixMilli(r.UpdatedAt),
	}
	if err := json.Unmarshal([]byte(r.Kinds), &c.Kinds); err != nil {
		return Consumer{}, err
	}
	if err := json.Unmarshal([]byte(r.Providers), &c.Providers); err != nil {
		return Consumer{}, err
	}
	return c, nil
}

// UpsertConsumer creates the subscription or replaces the settings of the
// one with the same name. The row keeps its id. The returned value has no
// secret.
func (s *Store) UpsertConsumer(ctx context.Context, c Consumer) (Consumer, error) {
	kinds, err := json.Marshal(nonNil(c.Kinds))
	if err != nil {
		return Consumer{}, err
	}
	providers, err := json.Marshal(nonNil(c.Providers))
	if err != nil {
		return Consumer{}, err
	}
	now := s.now().UnixMilli()
	row := consumerRow{
		Consumer: c.Name, URL: c.URL, Secret: c.Secret, Kinds: string(kinds), Providers: string(providers),
		CreatedAt: now, UpdatedAt: now,
	}
	var out Consumer
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "consumer"}},
			DoUpdates: clause.AssignmentColumns([]string{"url", "secret", "kinds", "providers", "updated_at"}),
		}).Create(&row).Error
		if err != nil {
			return err
		}
		var saved consumerRow
		if err := tx.Where("consumer = ?", c.Name).Take(&saved).Error; err != nil {
			return err
		}
		out, err = saved.consumer()
		return err
	})
	out.Secret = ""
	return out, err
}

// GetConsumer returns the subscription without its secret.
func (s *Store) GetConsumer(ctx context.Context, name string) (Consumer, bool, error) {
	var rows []consumerRow
	err := s.db.WithContext(ctx).Where("consumer = ?", name).Limit(1).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return Consumer{}, false, err
	}
	c, err := rows[0].consumer()
	c.Secret = ""
	return c, err == nil, err
}

// LoadConsumers returns every subscription with its secret, oldest first.
// Only the hub runtime calls it, to build the delivery sinks.
func (s *Store) LoadConsumers(ctx context.Context) ([]Consumer, error) {
	var rows []consumerRow
	if err := s.db.WithContext(ctx).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]Consumer, 0, len(rows))
	for _, r := range rows {
		c, err := r.consumer()
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// DeleteConsumer removes the subscription and every outbox row of its queue,
// so nothing that is still pending is delivered. A missing subscription is
// not an error.
func (s *Store) DeleteConsumer(ctx context.Context, name string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("sink_key = ?", config.ConsumerKey(name)).Delete(&outboxRow{}).Error; err != nil {
			return err
		}
		return tx.Where("consumer = ?", name).Delete(&consumerRow{}).Error
	})
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
