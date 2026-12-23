package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
)

type Delivery struct {
	ent.Schema
}

func (Delivery) Fields() []ent.Field {
	return []ent.Field{
		field.String("id"),
		field.Time("created_at"),
	}
}

func (Delivery) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "deliveries"}}
}
