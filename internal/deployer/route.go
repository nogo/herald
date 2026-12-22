package deployer

import (
	"github.com/nogo/herald/internal/compose"
)

// selectStackRoute resolves a stack's route the way a deploy does: an
// upstream's port stands in for the explicit port, and the host part of the
// upstream is returned for the caller to wire. upstreamHost is "" without an
// upstream.
func selectStackRoute(composeFile, service, port, upstream string) (route compose.Route, upstreamHost string, err error) {
	if upstream != "" {
		if upstreamHost, port, err = compose.ParseUpstream(upstream); err != nil {
			return compose.Route{}, "", err
		}
	}
	route, err = compose.SelectRoute(composeFile, service, port)
	return route, upstreamHost, err
}
