package bot

import (
	"context"
	"fmt"

	"github.com/google/go-github/v93/github"
	"github.com/shurcooL/githubv4"
	"golang.org/x/oauth2"

	"github.com/trim21/errgo"
	"github.com/trim21/maintenance-bot/internal/store"
)

type Clients struct {
	REST    *github.Client
	GraphQL *githubv4.Client
}

func NewTokenClients(token string) (*Clients, error) {
	if token == "" {
		return nil, fmt.Errorf("github token is empty")
	}
	httpClient := oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))
	rest, err := github.NewClient(github.WithHTTPClient(httpClient))
	if err != nil {
		return nil, errgo.Wrap(err, "create github client")
	}
	return &Clients{
		REST:    rest,
		GraphQL: githubv4.NewClient(httpClient),
	}, nil
}

func NewTokenEngine(st *store.Store, clients *Clients, configPath string) *Engine {
	e := NewEngine(st, nil, configPath)
	e.tokenClient = &clientPair{rest: clients.REST, v4: clients.GraphQL}
	return e
}
