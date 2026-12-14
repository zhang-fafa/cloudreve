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

// LikeCount holds the schema definition for the LikeCount entity.
// Redis is the real-time counter; this table is the reconciliation baseline
// and the fallback when Redis is unavailable.
type LikeCount struct {
	ent.Schema
}

// Fields of the LikeCount.
func (LikeCount) Fields() []ent.Field {
	return []ent.Field{
		field.String("biz_type").
			MaxLen(32),
		field.Int64("item_id"),
		field.Int64("count").
			Default(0),
		field.Time("created_at").
			Immutable().
			Default(time.Now).
			SchemaType(map[string]string{
				dialect.MySQL: "datetime",
			}),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now).
			SchemaType(map[string]string{
				dialect.MySQL: "datetime",
			}),
	}
}

// Indexes of the LikeCount. The unique index emulates the composite primary
// key (biz_type, item_id) from the design document.
func (LikeCount) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("biz_type", "item_id").
			Unique().
			StorageKey("uk_biz_item"),
	}
}

// Annotations of the LikeCount.
func (LikeCount) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "like_count"},
	}
}
