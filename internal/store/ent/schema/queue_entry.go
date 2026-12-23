package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type QueueEntry struct {
	ent.Schema
}

func (QueueEntry) Fields() []ent.Field {
	return []ent.Field{
		field.String("repo"),
		field.String("queue_name"),
		field.Int("pr_number"),
		field.String("head_sha").Default(""),
		field.String("rollback_sha").Default(""),
		field.String("merge_head_sha").Default(""),
		field.Time("enqueued_at"),
	}
}

func (QueueEntry) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("repo", "queue_name", "pr_number").Unique(),
	}
}

func (QueueEntry) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "queue_entries"}}
}
