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

// LikeRecord holds the schema definition for the LikeRecord entity.
// It is the authoritative source of "who liked which item".
type LikeRecord struct {
	ent.Schema
}

// Fields of the LikeRecord.
func (LikeRecord) Fields() []ent.Field {
	return []ent.Field{
		field.Int("user_id"),
		field.String("biz_type").
			MaxLen(32),
		field.Int64("item_id"),
		// 1 = liked, 0 = cancelled. Cancelling uses a soft update instead of
		// a physical delete to avoid write amplification when the user likes
		// the item again.
		field.Int("status").
			Default(1),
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

// Indexes of the LikeRecord. uk_user_item is the last line of defense for
// idempotency, idx_item_status serves "who liked this item" queries.
func (LikeRecord) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "biz_type", "item_id").
			Unique().
			StorageKey("uk_user_item"),
		index.Fields("biz_type", "item_id", "status").
			StorageKey("idx_item_status"),
		index.Fields("user_id", "biz_type", "status", "created_at").
			StorageKey("idx_user_like_list"),
	}
}

// Annotations of the LikeRecord.
func (LikeRecord) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "like_record"},
	}
}
