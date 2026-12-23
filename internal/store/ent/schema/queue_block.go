package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type QueueBlock struct {
	ent.Schema
}

func (QueueBlock) Fields() []ent.Field {
	return []ent.Field{
		field.String("repo"),
		field.Int("pr_number"),
		field.String("head_sha"),
		field.String("reason"),
		field.Time("updated_at"),
	}
}

func (QueueBlock) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("repo", "pr_number").Unique(),
	}
}

func (QueueBlock) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "queue_blocks"}}
}
