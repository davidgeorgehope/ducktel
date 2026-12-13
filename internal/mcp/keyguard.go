package mcp

import (
	"context"
	"encoding/json"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/davidgeorgehope/ducktel/internal/keys"
	"github.com/davidgeorgehope/ducktel/internal/telemetry"
)

// noTenantTools take no tenant argument. list_tenants answers from the key
// itself (see listTenants); flush_buffer is authorised by its own scope.
var noTenantTools = map[string]bool{
	"list_tenants": true,
	"flush_buffer": true,
}

type principalCtxKey struct{}

// principalFromContext returns the caller the key guard put on ctx, or the
// legacy (unrestricted) principal when there is none.
func principalFromContext(ctx context.Context) *keys.Principal {
	if p, ok := ctx.Value(principalCtxKey{}).(*keys.Principal); ok && p != nil {
		return p
	}
	return keys.LegacyPrincipal
}

// keyGuard enforces a per-client key's tenant binding in one place, for every
// tool and every events/* method, so a tool added later cannot forget it.
//
// For tools/call it resolves the "tenant" argument against the key before the
// tool sees it: a tenant the key does not cover is refused, and an omitted
// tenant is filled in when the key is bound to exactly one. Every request also
// carries the principal on its context, which the events methods read.
func (s *Server) keyGuard(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
		p := keys.LegacyPrincipal
		if s.principal != nil {
			if extra := req.GetExtra(); extra != nil {
				p = s.principal(extra.Header)
			}
		}
		ctx = context.WithValue(ctx, principalCtxKey{}, p)
		if p.Legacy || method != "tools/call" {
			return next(ctx, method, req)
		}
		call, ok := req.(*sdkmcp.CallToolRequest)
		if !ok || call.Params == nil || noTenantTools[call.Params.Name] {
			return next(ctx, method, req)
		}
		args := map[string]any{}
		if len(call.Params.Arguments) > 0 {
			if err := json.Unmarshal(call.Params.Arguments, &args); err != nil {
				// Let the tool's own decoding report malformed arguments.
				return next(ctx, method, req)
			}
		}
		requested, _ := args["tenant"].(string)
		tenant, err := telemetry.ResolveTenant(p, requested)
		if err != nil {
			res := &sdkmcp.CallToolResult{IsError: true, Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: err.Error()}}}
			return res, nil
		}
		if tenant != requested {
			args["tenant"] = tenant
			raw, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			call.Params.Arguments = raw
		}
		return next(ctx, method, req)
	}
}
