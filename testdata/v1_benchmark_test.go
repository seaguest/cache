package cache

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
)

type sample struct {
	Name   string
	Nested map[string][]string
}

func BenchmarkL1(b *testing.B) {
	for _, size := range []int{1024, 10240} {
		for _, kind := range []string{"json", "proto"} {
			b.Run(fmt.Sprintf("%s/%d", kind, size), func(b *testing.B) {
				var value any
				if kind == "proto" {
					value, _ = structpb.NewStruct(map[string]any{"value": strings.Repeat("a", size)})
				} else {
					value = &sample{Name: "sample", Nested: map[string][]string{"value": {strings.Repeat("a", size)}}}
				}
				c := &cache{mem: &memCache{}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
				c.options.Namespace = "bench"
				c.options.GetPolicy = GetPolicyReturnExpired
				c.mem.set(c.namespacedKey("item"), newItem(value, time.Hour))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var err error
					if kind == "proto" {
						var dst structpb.Struct
						err = c.GetObject(context.Background(), "item", &dst, time.Hour, func() (any, error) { panic("unexpected load") })
					} else {
						var dst sample
						err = c.GetObject(context.Background(), "item", &dst, time.Hour, func() (any, error) { panic("unexpected load") })
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
