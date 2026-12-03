package docker_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
)

func BenchmarkDockerFileDelivery(b *testing.B) {
	p, err := docker.New(docker.Config{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	sb, err := p.Provision(ctx, sandbox.Spec{SessionID: domain.NewID("sesn"), Image: testImage, Workdir: "/workspace"})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := sb.Destroy(ctx); err != nil {
			b.Error(err)
		}
	})
	data := bytes.Repeat([]byte("sample fixtures\n"), 2<<20)
	const path = "/workspace/benchmark"
	batch := []sandbox.FileWrite{
		{Path: path + "-a", Data: data[:len(data)/2]},
		{Path: path + "-b", Data: data[len(data)/2:]},
	}
	for _, tc := range []struct {
		name  string
		write func() error
	}{
		{"buffered", func() error { return sb.WriteFile(ctx, path, data) }},
		{"streamed", func() error { return sb.WriteFileStream(ctx, path, bytes.NewReader(data), int64(len(data))) }},
		{"batch", func() error { return sb.WriteFiles(ctx, batch) }},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				if err := tc.write(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
