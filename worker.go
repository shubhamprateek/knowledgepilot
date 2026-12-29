package main

import (
	"context"
	"errors"
	"time"
)

func ingest(ctx context.Context, s *Store, ai AI, j Job) error {
	parse, cancel := context.WithTimeout(ctx, 12*time.Second)
	pages, err := extract(parse, j.Name, j.Raw)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return s.Fail(ctx, j, true, "Document could not be parsed; use a text-readable PDF, DOCX or UTF-8 text.")
	}
	chunks, err := chunkPages(pages)
	if err != nil {
		return s.Fail(ctx, j, true, "Document exceeds text or chunk limits.")
	}
	for i := 0; i < len(chunks); i += 12 {
		end := min(i+12, len(chunks))
		ss := make([]string, end-i)
		for k := i; k < end; k++ {
			ss[k-i] = chunks[k].Text
		}
		vecs, e := ai.Embed(ctx, ss, false)
		if e != nil || len(vecs) != len(ss) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return s.Fail(ctx, j, errors.Is(e, errQuota), "Embedding unavailable or free allowance exhausted.")
		}
		for k, v := range vecs {
			chunks[i+k].Vector = v
		}
	}
	return s.Complete(ctx, j, chunks)
}
func worker(ctx context.Context, s *Store, ai AI) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		op, cancel := context.WithTimeout(ctx, 5*time.Second)
		j, ok, err := s.Claim(op)
		cancel()
		if err != nil || !ok {
			continue
		}
		op, cancel = context.WithTimeout(ctx, 65*time.Second)
		_ = ingest(op, s, ai, j)
		cancel()
	}
}
