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

// DanmakuBlock records that a user does not want to see another user's danmaku.
type DanmakuBlock struct {
	ent.Schema
}

// Fields of the DanmakuBlock.
func (DanmakuBlock) Fields() []ent.Field {
	return []ent.Field{
		field.Int("user_id"),
		field.Int("blocked_user_id"),
		field.Time("created_at").
			Immutable().
			Default(time.Now).
			SchemaType(map[string]string{
				dialect.MySQL: "datetime",
			}),
	}
}

// Indexes of the DanmakuBlock.
func (DanmakuBlock) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "blocked_user_id").
			Unique().
			StorageKey("uk_user_blocked"),
		index.Fields("user_id").
			StorageKey("idx_user"),
	}
}

// Annotations of the DanmakuBlock.
func (DanmakuBlock) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "danmaku_block"},
	}
}
