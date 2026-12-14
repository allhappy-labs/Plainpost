package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

// conformanceRoute is one device route a Node serves. A dynamic route is a
// family under Path (a prefix); a case covers it with a templated Route
// under that prefix ("/v1/drafts/{draftID}"). Method is always pinned: by
// the parse, or by conformancePinnedMethods for the few routes whose method
// the parse can't read.
type conformanceRoute struct {
	Method, Path string
	Dynamic      bool
}

func (route conformanceRoute) String() string {
	if route.Dynamic {
		return route.Method + " " + route.Path + "{…}"
	}
	return route.Method + " " + route.Path
}

func (route conformanceRoute) coveredBy(c conformanceCase) bool {
	if route.Method != c.Method {
		return false
	}
	if route.Dynamic {
		return strings.HasPrefix(c.Route, route.Path) && strings.Contains(c.Route, "{")
	}
	return c.Route == route.Path
}

// conformanceRoutePackages are the packages that serve device routes on the
// client listener: the client API, the account trust and join routes, the
// Central link and push-token routes, and the erase authorization route.
var conformanceRoutePackages = []string{"clientapi", "accounttrust", "centrallink", "eraseauth"}

// conformanceAdminRoutes are the tenant admin routes a case covers directly
// (multi mode only; the admin listener is not a device route). The routes
// themselves are tested in package tenantadmin.
var conformanceAdminRoutes = []conformanceRoute{
	{Method: "GET", Path: "/admin/v1/erasures"},
	{Method: "POST", Path: "/admin/v1/tenants/{id}/erase-schedule"},
}

// conformancePinnedMethods are the routes whose method the parse can't
// read: the calendar table chooses it with a local variable (GET for
// capabilities, POST for the rest). The test fails if the parse can't pin
// any other route, or if an entry here names no parsed route.
var conformancePinnedMethods = map[string]string{
	"/v1/calendar/capabilities":           "GET",
	"/v1/calendar/connections/read":       "POST",
	"/v1/calendar/connections/configure":  "POST",
	"/v1/calendar/connections/disconnect": "POST",
	"/v1/calendar/window":                 "POST",
	"/v1/calendar/event":                  "POST",
	"/v1/calendar/invitations":            "POST",
	"/v1/calendar/commands":               "POST",
	"/v1/calendar/operations/read":        "POST",
}

// conformanceLiteralSources are every package of the Node's server that
// names a "/v1/…" path: the backstop requires each such literal to be a
// case's route (or prefix) or excluded below, whatever code style serves it.
var conformanceLiteralSources = []string{
	"internal/node/clientapi", "internal/node/accounttrust", "internal/node/centrallink", "internal/node/eraseauth",
	"internal/node/httpserver", "cmd/plainpost-sync-node",
}

// conformanceLiteralExclusions are "/v1/…" literals in those sources that
// are not device routes a case can cover, each with its reason.
var conformanceLiteralExclusions = map[string]string{
	"/v1/bootstrap/enrollment-presentation": "bootstrap route: every node's setup presents the Node through it (conformanceGenesis); a failure fails the node's setup",
	"/v1/bootstrap/genesis":                 "bootstrap route: every node's setup admits its device through it (conformanceGenesis)",
	"/v1/links/self":                        "outbound: the Node's Central API client (centrallink), not a route it serves",
	"/v1/links/self/credential":             "outbound: the Node's Central API client",
	"/v1/links/self/entitlements":           "outbound: the Node's Central API client",
	"/v1/links/self/recipients":             "outbound: the Node's Central API client",
	"/v1/links/delete\n":                    "operator output: the deletion order's instructions printed by the operations CLI",
}

type routeParse struct {
	constants map[string]string
	functions map[string]*ast.FuncDecl
	files     []*ast.File
}

func parseRoutePackage(t *testing.T, directory string) routeParse {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(directory, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	result := routeParse{constants: map[string]string{}, functions: map[string]*ast.FuncDecl{}}
	fileSet := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		result.files = append(result.files, file)
		for _, declaration := range file.Decls {
			switch value := declaration.(type) {
			case *ast.FuncDecl:
				if value.Recv == nil && value.Body != nil {
					result.functions[value.Name.Name] = value
				}
			case *ast.GenDecl:
				if value.Tok != token.CONST {
					continue
				}
				for _, spec := range value.Specs {
					spec := spec.(*ast.ValueSpec)
					for index, name := range spec.Names {
						if index < len(spec.Values) {
							if literal, ok := spec.Values[index].(*ast.BasicLit); ok && literal.Kind == token.STRING {
								result.constants[name.Name], _ = strconv.Unquote(literal.Value)
							}
						}
					}
				}
			}
		}
	}
	return result
}

func (p routeParse) resolve(expression ast.Expr) (string, bool) {
	switch value := expression.(type) {
	case *ast.BasicLit:
		if value.Kind != token.STRING {
			return "", false
		}
		text, err := strconv.Unquote(value.Value)
		return text, err == nil
	case *ast.Ident:
		text, ok := p.constants[value.Name]
		return text, ok
	}
	return "", false
}

func isRequestPath(expression ast.Expr) bool {
	switch value := expression.(type) {
	case *ast.Ident:
		return value.Name == "path"
	case *ast.SelectorExpr:
		inner, ok := value.X.(*ast.SelectorExpr)
		return ok && value.Sel.Name == "Path" && inner.Sel.Name == "URL"
	}
	return false
}

func isRoute(text string) bool { return strings.HasPrefix(text, "/v1/") }

func httpMethodOf(expression ast.Expr) (string, bool) {
	selector, ok := expression.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	receiver, ok := selector.X.(*ast.Ident)
	if !ok || receiver.Name != "http" || !strings.HasPrefix(selector.Sel.Name, "Method") {
		return "", false
	}
	return strings.ToUpper(strings.TrimPrefix(selector.Sel.Name, "Method")), true
}

// methodsIn are the http.Method* node names, and those of the package's
// serve* functions it calls (one level), so a route handed to its own
// function is pinned by that function.
func (p routeParse) methodsIn(node ast.Node) []string {
	var methods []string
	add := func(method string) {
		if !slices.Contains(methods, method) {
			methods = append(methods, method)
		}
	}
	visit := func(node ast.Node, follow bool) {}
	visit = func(node ast.Node, follow bool) {
		ast.Inspect(node, func(inner ast.Node) bool {
			switch value := inner.(type) {
			case ast.Expr:
				if method, ok := httpMethodOf(value); ok {
					add(method)
				}
				if call, ok := value.(*ast.CallExpr); ok && follow {
					if name, ok := call.Fun.(*ast.Ident); ok && strings.HasPrefix(name.Name, "serve") {
						if function := p.functions[name.Name]; function != nil {
							visit(function.Body, false)
						}
					}
				}
			}
			return true
		})
	}
	visit(node, true)
	sort.Strings(methods)
	return methods
}

func (p routeParse) prefixCall(expression ast.Expr) (string, bool) {
	call, ok := expression.(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return "", false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if receiver, ok := selector.X.(*ast.Ident); !ok || receiver.Name != "strings" {
		return "", false
	}
	switch selector.Sel.Name {
	case "HasPrefix", "CutPrefix", "TrimPrefix":
	default:
		return "", false
	}
	if !isRequestPath(call.Args[0]) {
		return "", false
	}
	prefix, ok := p.resolve(call.Args[1])
	return prefix, ok && isRoute(prefix)
}

// pathCompare reads `path == "…"` (either side) and, joined with &&, the
// request method it requires (`request.Method == http.MethodX`).
func (p routeParse) pathCompare(expression ast.Expr) (path, method string, ok bool) {
	binary, isBinary := expression.(*ast.BinaryExpr)
	if !isBinary {
		return "", "", false
	}
	if binary.Op == token.LAND {
		path, _, ok = p.pathCompare(binary.X)
		if !ok {
			return "", "", false
		}
		if comparison, isComparison := binary.Y.(*ast.BinaryExpr); isComparison && comparison.Op == token.EQL {
			method, _ = httpMethodOf(comparison.Y)
		}
		return path, method, true
	}
	if binary.Op != token.EQL {
		return "", "", false
	}
	for _, pair := range [][2]ast.Expr{{binary.X, binary.Y}, {binary.Y, binary.X}} {
		if isRequestPath(pair[0]) {
			if text, found := p.resolve(pair[1]); found && isRoute(text) {
				return text, "", true
			}
		}
	}
	return "", "", false
}

// deviceRoutes parses the route packages for every route they serve, each
// with its methods: the route switches (`case path == …`, `case
// strings.HasPrefix(path, …)`, `case request.URL.Path == X && request.Method
// == http.MethodY`), `if path == …` handlers, the mailModeRouteMethods
// matrix, `switch path` tables, and segment families bound by
// TrimPrefix/CutPrefix (split into segments, or handed on).
func deviceRoutes(t *testing.T) ([]conformanceRoute, []string) {
	t.Helper()
	routes := map[string]conformanceRoute{}
	unpinned := map[string]bool{}
	add := func(path string, methods []string, dynamic bool) {
		if len(methods) == 0 {
			unpinned[path] = true
			return
		}
		for _, method := range methods {
			route := conformanceRoute{Method: method, Path: path, Dynamic: dynamic}
			routes[route.String()] = route
		}
	}
	for _, name := range conformanceRoutePackages {
		p := parseRoutePackage(t, filepath.Join("..", "..", "internal", "node", name))
		for _, file := range p.files {
			ast.Inspect(file, func(node ast.Node) bool {
				switch value := node.(type) {
				case *ast.FuncDecl:
					if value.Body != nil {
						p.segmentRoutes(value.Body, add)
					}
				case *ast.IfStmt:
					if path, method, ok := p.pathCompare(value.Cond); ok {
						methods := p.methodsIn(value.Body)
						if method != "" {
							methods = []string{method}
						}
						add(path, methods, false)
					}
				case *ast.SwitchStmt:
					if value.Tag != nil && isRequestPath(value.Tag) {
						for _, statement := range value.Body.List {
							for _, expression := range statement.(*ast.CaseClause).List {
								if text, ok := p.resolve(expression); ok && isRoute(text) {
									add(text, nil, false)
								}
							}
						}
						return true
					}
					if value.Tag != nil {
						return true
					}
					for _, statement := range value.Body.List {
						clause := statement.(*ast.CaseClause)
						methods := p.methodsIn(&ast.BlockStmt{List: clause.Body})
						for _, expression := range clause.List {
							if path, method, ok := p.pathCompare(expression); ok {
								if method != "" {
									add(path, []string{method}, false)
								} else {
									add(path, methods, false)
								}
							}
							if prefix, ok := p.prefixCall(expression); ok && len(methods) > 0 && !p.dispatches(clause) {
								add(prefix, methods, true)
							}
						}
					}
				case *ast.ValueSpec:
					for index, name := range value.Names {
						if name.Name != "mailModeRouteMethods" || index >= len(value.Values) {
							continue
						}
						for _, element := range value.Values[index].(*ast.CompositeLit).Elts {
							pair := element.(*ast.KeyValueExpr)
							path, pathOK := p.resolve(pair.Key)
							method, methodOK := httpMethodOf(pair.Value)
							if pathOK && methodOK {
								add(path, []string{method}, false)
							}
						}
					}
				}
				return true
			})
		}
	}
	// A path the parse found with methods somewhere is pinned.
	var missing []string
	for path := range unpinned {
		pinned := false
		for _, route := range routes {
			if route.Path == path && !route.Dynamic {
				pinned = true
			}
		}
		if pinned {
			continue
		}
		if method, ok := conformancePinnedMethods[path]; ok {
			add(path, []string{method}, false)
			continue
		}
		missing = append(missing, path)
	}
	result := make([]conformanceRoute, 0, len(routes))
	for _, route := range routes {
		result = append(result, route)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].String() < result[j].String() })
	sort.Strings(missing)
	return result, missing
}

// dispatches reports a route-switch arm that hands the request to another
// table (calendar, mail, user records): its prefix is not a route itself.
func (p routeParse) dispatches(clause *ast.CaseClause) bool {
	direct := 0
	ast.Inspect(&ast.BlockStmt{List: clause.Body}, func(node ast.Node) bool {
		if expression, ok := node.(ast.Expr); ok {
			if _, ok := httpMethodOf(expression); ok {
				direct++
			}
		}
		return true
	})
	return direct == 0
}

// segmentRoutes finds the routes a prefix-bound segment variable serves in
// one function: `rest := strings.TrimPrefix(path, P)` (the whole function) or
// `if rest, ok := strings.CutPrefix(path, P)` (that if's body). A literal
// compared with it is an exact route (pinned by its if's methods); one split
// into segments or handed on is a templated family under P.
func (p routeParse) segmentRoutes(body *ast.BlockStmt, add func(string, []string, bool)) {
	binding := func(statement ast.Stmt) (string, string, bool) {
		assign, ok := statement.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			return "", "", false
		}
		prefix, ok := p.prefixCall(assign.Rhs[0])
		if !ok {
			return "", "", false
		}
		name, ok := assign.Lhs[0].(*ast.Ident)
		return name.Name, prefix, ok
	}
	type scope struct {
		node  ast.Node
		bound map[string]string
	}
	bound := map[string]string{}
	for _, statement := range body.List {
		if name, prefix, ok := binding(statement); ok {
			bound[name] = prefix
		}
	}
	scopes := []scope{{body, bound}}
	ast.Inspect(body, func(node ast.Node) bool {
		if statement, ok := node.(*ast.IfStmt); ok && statement.Init != nil {
			if name, prefix, ok := binding(statement.Init); ok {
				scopes = append(scopes, scope{statement.Body, map[string]string{name: prefix}})
			}
		}
		return true
	})
	for _, current := range scopes {
		ast.Inspect(current.node, func(node ast.Node) bool {
			switch expression := node.(type) {
			case *ast.IfStmt:
				comparison, ok := expression.Cond.(*ast.BinaryExpr)
				if !ok || comparison.Op != token.EQL {
					return true
				}
				name, ok := comparison.X.(*ast.Ident)
				if !ok {
					return true
				}
				if prefix, ok := current.bound[name.Name]; ok {
					if text, ok := p.resolve(comparison.Y); ok && text != "" {
						add(prefix+text, p.methodsIn(expression.Body), false)
					}
				}
			case *ast.CallExpr:
				for _, argument := range expression.Args {
					name, ok := argument.(*ast.Ident)
					if !ok {
						continue
					}
					prefix, ok := current.bound[name.Name]
					if !ok {
						continue
					}
					selector, isSelector := expression.Fun.(*ast.SelectorExpr)
					if !isSelector {
						// Handed on as the segment (serveMailScopedMessageHTTP(…, rest)).
						add(prefix, p.methodsIn(expression), true)
						continue
					}
					receiver, ok := selector.X.(*ast.Ident)
					if !ok || receiver.Name != "strings" || selector.Sel.Name != "Split" {
						continue
					}
					// A segment split: the family's methods are the ones the
					// function compares the request method to.
					var methods []string
					ast.Inspect(body, func(node ast.Node) bool {
						comparison, ok := node.(*ast.BinaryExpr)
						if !ok || (comparison.Op != token.NEQ && comparison.Op != token.EQL) {
							return true
						}
						if method, ok := httpMethodOf(comparison.Y); ok && !slices.Contains(methods, method) {
							methods = append(methods, method)
						}
						return true
					})
					add(prefix, methods, true)
				}
			}
			return true
		})
	}
}

// v1Literals are every "/v1/…" string literal in the Node's server sources
// (non-test files).
func v1Literals(t *testing.T) []string {
	t.Helper()
	found := map[string]bool{}
	for _, directory := range conformanceLiteralSources {
		files, err := filepath.Glob(filepath.Join("..", "..", directory, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		fileSet := token.NewFileSet()
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fileSet, name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(file, func(node ast.Node) bool {
				if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING {
					if text, err := strconv.Unquote(literal.Value); err == nil && isRoute(text) {
						found[text] = true
					}
				}
				return true
			})
		}
	}
	result := make([]string, 0, len(found))
	for text := range found {
		result = append(result, text)
	}
	sort.Strings(result)
	return result
}

// conformanceCapabilities is every capability GET /v1/capabilities lists on
// a multi-mode Node: nodeFeatures and the account trust and Central link
// features the client auth adds.
func conformanceCapabilities() []string {
	return append(nodeFeatures(tenant.Multi), accounttrust.RecoveryCapability, accounttrust.TrustCapability, linkwire.Capability)
}

// Every device route the Node serves has a conformance case with its exact
// method, every "/v1/…" literal in the server's sources is covered or
// excluded with a reason, every capability has a case, and every case names
// a real route.
func TestConformanceCoversEveryRouteAndCapability(t *testing.T) {
	routes, unpinned := deviceRoutes(t)
	if len(unpinned) > 0 {
		t.Errorf("routes whose method neither the parse nor conformancePinnedMethods pins: %v", unpinned)
	}
	// A parse that found nothing would cover everything: pin the shape.
	if len(routes) < 60 {
		t.Fatalf("parsed only %d device routes: %v", len(routes), routes)
	}
	for path := range conformancePinnedMethods {
		if !slices.ContainsFunc(routes, func(route conformanceRoute) bool { return route.Path == path }) {
			t.Errorf("conformancePinnedMethods names %s, which no route serves", path)
		}
	}
	var uncovered []string
	for _, route := range routes {
		if !slices.ContainsFunc(conformanceCases, route.coveredBy) {
			uncovered = append(uncovered, route.String())
		}
	}
	if len(uncovered) > 0 {
		t.Errorf("%d device routes have no conformance case:\n  %s", len(uncovered), strings.Join(uncovered, "\n  "))
	}
	for _, literal := range v1Literals(t) {
		if _, excluded := conformanceLiteralExclusions[literal]; excluded {
			continue
		}
		covered := slices.ContainsFunc(conformanceCases, func(c conformanceCase) bool {
			return c.Route == literal || (strings.HasSuffix(literal, "/") && strings.HasPrefix(c.Route, literal))
		})
		if !covered {
			t.Errorf("%q in the Node's sources is neither a case's route nor excluded with a reason", literal)
		}
	}
	for literal := range conformanceLiteralExclusions {
		if !slices.Contains(v1Literals(t), literal) {
			t.Errorf("conformanceLiteralExclusions names %q, which no source has", literal)
		}
	}
	var missing []string
	for _, feature := range conformanceCapabilities() {
		if !slices.ContainsFunc(conformanceCases, func(c conformanceCase) bool { return c.Capability == feature }) {
			missing = append(missing, feature)
		}
	}
	if len(missing) > 0 {
		t.Errorf("capabilities without a conformance case: %v", missing)
	}
	names := map[string]bool{}
	for _, c := range conformanceCases {
		name := conformanceCaseName(c)
		if names[name] {
			t.Errorf("two conformance cases are named %q", name)
		}
		names[name] = true
		if c.Run == nil || c.Method == "" {
			t.Errorf("conformance case %s has no method or no run", name)
		}
		if !slices.ContainsFunc(routes, func(route conformanceRoute) bool { return route.coveredBy(c) }) && !slices.ContainsFunc(conformanceAdminRoutes, func(route conformanceRoute) bool { return route.coveredBy(c) }) {
			t.Errorf("conformance case %s names no device route or tenant admin route with that method", name)
		}
	}
}
