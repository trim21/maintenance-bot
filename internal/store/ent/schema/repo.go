package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
)

type Repo struct {
	ent.Schema
}

func (Repo) Fields() []ent.Field {
	return []ent.Field{
		field.String("id"),
		field.String("owner"),
		field.String("name"),
		field.Int64("installation_id"),
		field.String("default_branch"),
		field.String("default_branch_sha").Default(""),
		field.Time("updated_at"),
		field.String("migration_state").Default(""),
		field.Int("migration_pr_number").Default(0),
		field.String("migration_pr_url").Default(""),
		field.String("migration_branch").Default(""),
		field.String("migration_legacy_sha").Default(""),
		field.Time("migration_next_attempt_at"),
		field.Time("migration_created_at"),
		field.Time("migration_last_checked_at"),
		field.String("migration_error").Default(""),
	}
}

func (Repo) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "repos"}}
}
