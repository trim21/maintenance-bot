package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type Job struct {
	ent.Schema
}

func (Job) Fields() []ent.Field {
	return []ent.Field{
		field.String("id"),
		field.String("kind"),
		field.String("payload"),
		field.String("pending_payload").Default(""),
		field.String("dedup_key").Default(""),
		field.String("status"),
		field.Int("attempts").Default(0),
		field.Time("available_at"),
		field.Time("lease_until"),
		field.String("locked_by").Default(""),
		field.String("last_error").Default(""),
		field.Time("created_at"),
		field.Time("updated_at"),
	}
}

func (Job) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("status", "available_at").StorageKey("jobs_available_idx"),
		index.Fields("dedup_key", "status").StorageKey("jobs_dedup_idx"),
	}
}

func (Job) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "jobs"}}
}
