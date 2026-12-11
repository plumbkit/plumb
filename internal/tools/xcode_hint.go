package tools

import "context"

// XcodeHintFn returns an actionable note for a workspace or document URI, for
// the caller in ctx: the build-server state it describes is that caller's
// project's. It is nil-safe at each call site and keeps filesystem inspection
// outside the tool package.
type XcodeHintFn func(ctx context.Context, uri string) string

// XcodeProofFn records that SourceKit-LSP returned a non-empty semantic result
// for the caller in ctx. It is deliberately separate from configuration and
// warm-up state: only a real definition, reference, or workspace-symbol response
// proves semantic readiness — and only for the project that answered.
type XcodeProofFn func(ctx context.Context)

func recordXcodeProof(ctx context.Context, fn XcodeProofFn, proven bool) {
	if proven && fn != nil {
		fn(ctx)
	}
}

func appendXcodeHint(ctx context.Context, result, uri string, fn XcodeHintFn) string {
	if fn == nil {
		return result
	}
	return result + fn(ctx, uri)
}
