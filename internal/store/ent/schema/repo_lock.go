package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
)

type RepoLock struct {
	ent.Schema
}

func (RepoLock) Fields() []ent.Field {
	return []ent.Field{
		field.String("id"),
		field.String("owner"),
		field.Time("expires_at"),
	}
}

func (RepoLock) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "repo_locks"}}
}
