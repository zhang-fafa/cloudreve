package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// ModerationLog records moderation and governance actions for interaction
// items such as danmaku.
type ModerationLog struct {
	ent.Schema
}

// Fields of the ModerationLog.
func (ModerationLog) Fields() []ent.Field {
	return []ent.Field{
		field.String("biz_type").
			MaxLen(16),
		field.Int64("item_id"),
		// create / report / audit / admin.
		field.String("scene").
			MaxLen(32),
		// pass / pending / reject / hide / restore / delete.
		field.String("action").
			MaxLen(32),
		field.String("rule").
			MaxLen(128).
			Default(""),
		field.Int("operator_id").
			Default(0),
		field.Text("detail"),
		field.Time("created_at").
			Immutable().
			Default(time.Now).
			SchemaType(map[string]string{
				dialect.MySQL: "datetime",
			}),
	}
}

// Indexes of the ModerationLog.
func (ModerationLog) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("biz_type", "item_id", "created_at").
			StorageKey("idx_moderation_item"),
		index.Fields("operator_id", "created_at").
			StorageKey("idx_moderation_operator"),
	}
}

// Annotations of the ModerationLog.
func (ModerationLog) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "moderation_log"},
	}
}
