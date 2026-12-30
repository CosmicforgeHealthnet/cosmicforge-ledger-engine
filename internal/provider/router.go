package provider

import (
	"context"
	"errors"
)

// Book is where it is written which provider has which request, and how each one is doing.
type Book interface {
	// Take says who gets this request and writes it down, before anything is sent. Empty: nobody can take it now.
	Take(ctx context.Context, r Request, known []string) (string, error)
	// Holder says who got it. Empty: it was never sent.
	Holder(context.Context, Request) (string, error)
	// Note writes down an answer. problem means that there was none.
	Note(ctx context.Context, r Request, code string, sent, problem bool, answer Evidence) error
}

// Router is an Adapter that passes each request to one of several providers, and from then on asks only that one about it.
// A request goes to another provider only when the first one says that it never came; an unclear one never moves.
type Router struct {
	Providers []Provider
	Book      Book
}

var errOther = errors.New("the answer is not from the provider that was asked")

func (r Router) Execute(ctx context.Context, q Request) (Evidence, error) {
	code, e := r.Book.Take(ctx, q, Knows(r.Providers, func(p Provider) bool { return p.Out != nil }))
	if e != nil || code == "" {
		return Evidence{Outcome: Unknown}, e // not sent: the money stays held until somebody can take it
	}
	return r.ask(ctx, q, code, true)
}

func (r Router) Verify(ctx context.Context, q Request) (Evidence, error) {
	code, e := r.Book.Holder(ctx, q)
	if e != nil {
		return Evidence{}, e
	}
	if code == "" {
		return Evidence{Outcome: NotFound}, nil
	}
	return r.ask(ctx, q, code, false)
}

func (r Router) ask(ctx context.Context, q Request, code string, send bool) (Evidence, error) {
	out := Find(r.Providers, code).Out
	if out == nil {
		return Evidence{}, errors.New("this release does not know the provider of this request")
	}
	do := out.Verify
	if send {
		do = out.Execute
	}
	answer, e := do(ctx, q)
	if e == nil && answer.Final() && answer.Provider != code {
		e = errOther
	}
	if e != nil {
		answer = Evidence{Outcome: Unknown}
	}
	// The time of the provider may be over, but what it did is still written down.
	if x := r.Book.Note(context.WithoutCancel(ctx), q, code, send, e != nil, answer); x != nil {
		return Evidence{}, x
	}
	return answer, e
}
