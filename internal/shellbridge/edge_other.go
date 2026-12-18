//go:build !windows

package shellbridge

import "context"

const edgeSupported = false

func showWorkerEdge(context.Context, string) error { return edgeFailure() }
