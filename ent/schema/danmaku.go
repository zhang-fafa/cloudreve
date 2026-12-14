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

// Danmaku holds the schema definition for a bullet comment tied to a video file.
type Danmaku struct {
	ent.Schema
}

// Fields of the Danmaku.
func (Danmaku) Fields() []ent.Field {
	return []ent.Field{
		field.Int("file_id"),
		field.Int("owner_id"),
		field.String("content").
			MaxLen(200).
			SchemaType(map[string]string{
				dialect.MySQL: "varchar(100)",
			}),
		// Position in milliseconds relative to the beginning of the video.
		field.Int("position_ms"),
		// 1 = scrolling, 2 = top, 3 = bottom.
		field.Int("mode").
			Default(1),
		// 0xRRGGBB.
		field.Int("color").
			Default(0xFFFFFF),
		// 1 = small, 2 = normal, 3 = large.
		field.Int("font_size").
			Default(1),
		// 0 = pending, 1 = published, 2 = rejected, 3 = deleted, 4 = hidden.
		field.Int("status").
			Default(1),
		field.String("client_msg_id").
			MaxLen(64).
			Default(""),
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
		field.Time("deleted_at").
			Optional().
			Nillable().
			SchemaType(map[string]string{
				dialect.MySQL: "datetime",
			}),
	}
}

// Indexes of the Danmaku.
func (Danmaku) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("file_id", "owner_id", "client_msg_id").
			Unique().
			StorageKey("uk_client"),
		index.Fields("file_id", "status", "position_ms", "id").
			StorageKey("idx_file_time"),
		index.Fields("file_id", "status", "created_at").
			StorageKey("idx_file_created"),
		index.Fields("owner_id", "created_at").
			StorageKey("idx_owner"),
	}
}

// Annotations of the Danmaku.
func (Danmaku) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "danmaku"},
	}
}
