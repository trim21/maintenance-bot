package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type CheckRun struct {
	ent.Schema
}

func (CheckRun) Fields() []ent.Field {
	return []ent.Field{
		field.String("repo"),
		field.String("head_sha"),
		field.String("name"),
		field.Int64("check_run_id"),
		field.Time("updated_at"),
	}
}

func (CheckRun) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("repo", "head_sha", "name").Unique(),
	}
}

func (CheckRun) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "check_runs"}}
}
