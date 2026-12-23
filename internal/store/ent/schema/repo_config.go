package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type RepoConfig struct {
	ent.Schema
}

func (RepoConfig) Fields() []ent.Field {
	return []ent.Field{
		field.String("repo"),
		field.String("commit_sha"),
		field.String("path"),
		field.String("content"),
		field.Time("fetched_at"),
	}
}

func (RepoConfig) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("repo", "commit_sha", "path").Unique(),
	}
}

func (RepoConfig) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "repo_configs"}}
}
