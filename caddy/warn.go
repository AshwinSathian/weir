package weircaddy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp/headers"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"
)

// perClientPrefixes start Caddy placeholders whose value depends on the
// client that triggered the fetch even though the forwarded request has a
// replacer of its own (08 §6, T-4, T-45): the peer address, which the
// forwarded request keeps, and Caddy variables, which are copied from the
// client's request. Best effort: regexp Replace ops are not inspected.
var perClientPrefixes = []string{
	"{http.request.remote", "{http.vars.", "{remote", "{client_ip}",
}

// clientReplacerPrefixes are the further placeholders that read the
// triggering client's request when client_placeholders keeps its replacer.
var clientReplacerPrefixes = []string{
	"{http.request.header.", "{http.request.cookie.",
	"{http.request.uri.query", "{http.auth.", "{http.request.tls.client",
	"{http.request.uri}", "{http.request.uuid}", "{http.request.proto}", "{http.request.tls.server_name}",
	"{http.request.tls.version}", "{http.request.tls.cipher_suite}", "{http.request.tls.proto}", "{http.regexp.", "{http.request.orig_uri", "{uri", "{query", "{header.", "{cookie.",
}

// chainWarnings inspects the handlers that run after self in one route and
// returns operator warnings (08 §6). Best effort: it only sees handlers Caddy
// compiled into the same route.
func chainWarnings(route []caddyhttp.MiddlewareHandler, self *Handler) []string {
	i := slices.IndexFunc(route, func(m caddyhttp.MiddlewareHandler) bool { return m == caddyhttp.MiddlewareHandler(self) })
	if i < 0 {
		return nil
	}
	var out []string
	for _, m := range route[i+1:] {
		switch x := m.(type) {
		case *reverseproxy.Handler:
			var ops *headers.HeaderOps
			if x.Headers != nil {
				ops = x.Headers.Request
			}
			if ops == nil || !deletes(ops.Delete, "X-Forwarded-For") {
				out = append(out, fmt.Sprintf("weir %q: reverse_proxy after weir adds the client address in X-Forwarded-For to cacheable requests; "+
					"add header_up -X-Forwarded-For or the origin may vary responses on an unkeyed input (docs/08 §6)", self.Name))
			}
			out = append(out, placeholderWarnings(self, ops)...)
		case *headers.Handler:
			out = append(out, placeholderWarnings(self, x.Request)...)
		case *Handler:
			// ADP-14: the inner engine becomes the outer one's origin, so
			// responses are cached, limited and broken twice and the inner
			// Cache-Status is stored by the outer cache.
			out = append(out, fmt.Sprintf("weir %q: another weir handler (%q) runs after it in the same route; "+
				"the inner cache becomes the outer one's origin. Use one weir per route (docs/08 §4)", self.Name, x.Name))
		}
	}
	return out
}

func deletes(list []string, name string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.EqualFold(s, name) })
}

func placeholderWarnings(self *Handler, ops *headers.HeaderOps) []string {
	if ops == nil {
		return nil
	}
	for _, hdr := range []map[string][]string{ops.Set, ops.Add} {
		for name, vals := range hdr {
			for _, v := range vals {
				if hasPerClientPlaceholder(v, self.ClientPlaceholders) {
					return []string{fmt.Sprintf("weir %q: request header %q after weir uses a per-client placeholder (%s); "+
						"the first client's value reaches the origin on cacheable routes (docs/08 §6)", self.Name, name, v)}
				}
			}
		}
	}
	return nil
}

func hasPerClientPlaceholder(v string, clientReplacer bool) bool {
	has := func(p string) bool { return strings.Contains(v, p) }
	return slices.ContainsFunc(perClientPrefixes, has) || clientReplacer && slices.ContainsFunc(clientReplacerPrefixes, has)
}

// appWarnings finds self in the http app's routes, subroutes included, and
// returns chainWarnings for the route holding it.
func appWarnings(app *caddyhttp.App, self *Handler) []string {
	for _, srv := range app.Servers {
		if w, ok := routesWarnings(srv.Routes, self); ok {
			return w
		}
	}
	return nil
}

func routesWarnings(routes caddyhttp.RouteList, self *Handler) ([]string, bool) {
	for _, rt := range routes {
		if slices.ContainsFunc(rt.Handlers, func(m caddyhttp.MiddlewareHandler) bool { return m == caddyhttp.MiddlewareHandler(self) }) {
			return chainWarnings(rt.Handlers, self), true
		}
		for _, m := range rt.Handlers {
			if sub, ok := m.(*caddyhttp.Subroute); ok {
				if w, found := routesWarnings(sub.Routes, self); found {
					return w, true
				}
			}
		}
	}
	return nil, false
}
