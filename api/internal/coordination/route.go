package coordination

import "context"

type routeKey struct{}

// BackgroundRoute labels work that no HTTP route started.
const BackgroundRoute = "background"

// WithRoute labels ctx with the route pattern serving the request
// ("PATCH /api/projects/{id}"), which the workspace-lock statistics group by.
func WithRoute(ctx context.Context, pattern string) context.Context {
	if pattern == "" {
		return ctx
	}
	return context.WithValue(ctx, routeKey{}, pattern)
}

// Route reports the route WithRoute put on ctx, or BackgroundRoute.
func Route(ctx context.Context) string {
	if ctx != nil {
		if pattern, ok := ctx.Value(routeKey{}).(string); ok && pattern != "" {
			return pattern
		}
	}
	return BackgroundRoute
}
