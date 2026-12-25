//go:build windows

package daemon

import (
	"context"

	"kero/internal/proto"
)

type zshCompleter struct{}

func newZshCompleter(string) *zshCompleter { return &zshCompleter{} }
func (*zshCompleter) Warm()                {}
func (*zshCompleter) Ready() bool          { return false }
func (*zshCompleter) Close()               {}
func (*zshCompleter) Complete(_ context.Context, _ proto.CompleteParams) proto.CompleteResult {
	return proto.CompleteResult{}
}
