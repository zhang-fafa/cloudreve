package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/go-webauthn/webauthn/webauthn"
)

// Passkey holds the schema definition for the Passkey entity.
type Passkey struct {
	ent.Schema
}

// Fields of the Passkey.
func (Passkey) Fields() []ent.Field {
	return []ent.Field{
		field.Int("user_id"),
		field.String("credential_id"),
		field.String("name"),
		field.JSON("credential", &webauthn.Credential{}).
			Sensitive(),
		field.Time("used_at").
			Optional().
			Nillable().
			SchemaType(map[string]string{
				dialect.MySQL: "datetime",
			}),
	}
}

// Edges of the Passkey.
func (Passkey) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("user", User.Type).
			Field("user_id").
			Ref("passkey").
			Unique().
			Required(),
	}
}

func (Passkey) Mixin() []ent.Mixin {
	return []ent.Mixin{
		CommonMixin{},
	}
}

func (Passkey) Indexes() []ent.Index {
	return []ent.Index{
		// Since MySQL 5.7 with the DYNAMIC row format (the default) supports
		// 3072-byte indexes, a full-column index is valid for the 255-character
		// credential_id under utf8mb4. Keeping the index without a prefix also
		// matches databases created by earlier versions, so auto-migration does
		// not try to drop and recreate an index that is required by the
		// passkeys -> users foreign key.
		index.Fields("user_id", "credential_id").
			Unique(),
	}
}
