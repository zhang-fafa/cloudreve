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

// InteractionReport stores user reports for interaction items such as danmaku.
type InteractionReport struct {
	ent.Schema
}

// Fields of the InteractionReport.
func (InteractionReport) Fields() []ent.Field {
	return []ent.Field{
		field.String("biz_type").
			MaxLen(16),
		field.Int64("item_id"),
		field.Int("reporter_id"),
		// 1 spam, 2 abuse, 3 porn, 4 illegal, 5 infringement, 6 other.
		field.Int("reason_code"),
		field.String("detail").
			MaxLen(2000).
			Default("").
			SchemaType(map[string]string{
				dialect.MySQL: "varchar(500)",
			}),
		// 0 = pending, 1 = handled, 2 = rejected.
		field.Int("status").
			Default(0),
		field.Int("handled_by").
			Default(0),
		field.Time("handled_at").
			Optional().
			Nillable().
			SchemaType(map[string]string{
				dialect.MySQL: "datetime",
			}),
		field.Time("created_at").
			Immutable().
			Default(time.Now).
			SchemaType(map[string]string{
				dialect.MySQL: "datetime",
			}),
	}
}

// Indexes of the InteractionReport.
func (InteractionReport) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("biz_type", "item_id", "reporter_id").
			Unique().
			StorageKey("uk_reporter"),
		index.Fields("status", "created_at").
			StorageKey("idx_status"),
		index.Fields("biz_type", "item_id").
			StorageKey("idx_item"),
	}
}

// Annotations of the InteractionReport.
func (InteractionReport) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "interaction_report"},
	}
}
