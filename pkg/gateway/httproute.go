package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	matcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	corev1listers "k8s.io/client-go/listers/core/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewaylistersv1 "sigs.k8s.io/gateway-api/pkg/client/listers/apis/v1"
)

// noEffectiveBackendsError is returned when backendRefs is empty or every entry
// has weight 0.
type noEffectiveBackendsError struct{}

func (e *noEffectiveBackendsError) Error() string {
	return "no effective backends: backendRefs is empty or all weights are zero"
}

// directResponse makes a rule answer by itself instead of forwarding, so a rule
// that cannot be programmed still shadows lower precedence routes.
func directResponse(status uint32) *routev3.Route_DirectResponse {
	return &routev3.Route_DirectResponse{
		DirectResponse: &routev3.DirectResponseAction{Status: status},
	}
}

// newEnvoyRoute builds the name and match of an Envoy route. It returns a nil
// route and the reason to report when the match cannot be translated.
func newEnvoyRoute(httpRoute *gatewayv1.HTTPRoute, ruleIndex, matchIndex int, match gatewayv1.HTTPRouteMatch) (*routev3.Route, string) {
	routeMatch, dropReason := translateHTTPRouteMatch(match, httpRoute.Generation)
	if dropReason != nil {
		return nil, fmt.Sprintf("rule[%d] match[%d]: %s", ruleIndex, matchIndex, *dropReason)
	}
	return &routev3.Route{
		Name:  fmt.Sprintf("%s-%s-rule%d-match%d", httpRoute.Namespace, httpRoute.Name, ruleIndex, matchIndex),
		Match: routeMatch,
	}, ""
}

// routeRank is a route's position in the Gateway API conflict-resolution
// order, the tie-break between routes whose Envoy matches have equal
// precedence: the oldest HTTPRoute wins, then the alphabetically first
// namespace/name; within one HTTPRoute, the order of rules and matches in
// its spec.
type routeRank struct {
	created    time.Time
	namespace  string
	name       string
	ruleIndex  int
	matchIndex int
}

func (r routeRank) compare(o routeRank) int {
	if c := r.created.Compare(o.created); c != 0 {
		return c
	}
	if c := cmp.Compare(r.namespace, o.namespace); c != 0 {
		return c
	}
	if c := cmp.Compare(r.name, o.name); c != 0 {
		return c
	}
	if c := cmp.Compare(r.ruleIndex, o.ruleIndex); c != 0 {
		return c
	}
	return cmp.Compare(r.matchIndex, o.matchIndex)
}

// rankedRoute pairs an Envoy route with its rank so that orderRoutes can
// resolve equal-precedence matches explicitly instead of depending on the
// order routes were collected in.
type rankedRoute struct {
	route *routev3.Route
	rank  routeRank
}

func rankOf(httpRoute *gatewayv1.HTTPRoute, ruleIndex, matchIndex int) routeRank {
	return routeRank{
		created:    httpRoute.CreationTimestamp.Time,
		namespace:  httpRoute.Namespace,
		name:       httpRoute.Name,
		ruleIndex:  ruleIndex,
		matchIndex: matchIndex,
	}
}

// routeTranslationResult is everything a translated HTTPRoute contributes to the
// Envoy configuration, together with the conditions to report on its status.
type routeTranslationResult struct {
	routes      []rankedRoute
	backendRefs []gatewayv1.BackendRef
	// externalAuth is keyed by the Envoy HTTP filter name that the routes
	// reference in their typed_per_filter_config. Callers must install every
	// entry on the connection manager or Envoy rejects the route configuration.
	externalAuth map[string]*externalAuthResources

	// notAccepted is set (Accepted=False) when the entire route is rejected.
	notAccepted *metav1.Condition
	// resolvedRefsFailure is set (ResolvedRefs=False) only when a reference could
	// not be resolved; nil means the caller must set ResolvedRefs=True.
	resolvedRefsFailure *metav1.Condition
	// partiallyInvalid is set (PartiallyInvalid=True) when some rules were dropped.
	partiallyInvalid *metav1.Condition
}

// envoyDuration converts a Gateway API duration into an Envoy duration.
func envoyDuration(field string, value *gatewayv1.Duration) (*durationpb.Duration, error) {
	if value == nil {
		return nil, nil
	}
	d, err := time.ParseDuration(string(*value))
	if err != nil || d < 0 {
		return nil, fmt.Errorf("invalid %s %q", field, *value)
	}
	return durationpb.New(d), nil
}

// zeroToNil drops a 0s duration so that Envoy falls back to its default.
func zeroToNil(d *durationpb.Duration) *durationpb.Duration {
	if d != nil && d.AsDuration() == 0 {
		return nil
	}
	return d
}

// ruleTimeouts translates a rule's timeouts and retry stanzas into Envoy's
// route timeout and retry policy (GEP-1742, GEP-1731).
//
// Envoy carries the backendRequest timeout as the per-try timeout of the retry
// policy. Without retries a single backend request is the whole transaction,
// so backendRequest instead bounds the route timeout directly and no retry
// policy is emitted.
func ruleTimeouts(timeouts *gatewayv1.HTTPRouteTimeouts, retry *gatewayv1.HTTPRouteRetry) (*durationpb.Duration, *routev3.RetryPolicy, error) {
	var request, backendRequest *durationpb.Duration
	if timeouts != nil {
		var err error
		// timeouts.request -> Envoy's route timeout. 0s is kept as it is what
		// disables Envoy's default 15s timeout.
		request, err = envoyDuration("timeouts.request", timeouts.Request)
		if err != nil {
			return nil, nil, err
		}
		// timeouts.backendRequest 0s means no timeout, which is nil to Envoy.
		backendRequest, err = envoyDuration("timeouts.backendRequest", timeouts.BackendRequest)
		if err != nil {
			return nil, nil, err
		}
		backendRequest = zeroToNil(backendRequest)
	}

	var policy *routev3.RetryPolicy
	if retry != nil {
		var err error
		policy, err = retryPolicy(retry)
		if err != nil {
			return nil, nil, err
		}
	}
	if policy == nil {
		// No retries, or an explicit attempts: 0, so the backend request is
		// the whole transaction and backendRequest can bound it directly.
		return minTimeout(request, backendRequest), nil, nil
	}
	policy.PerTryTimeout = backendRequest
	return request, policy, nil
}

// minTimeout returns the tighter of the request and backendRequest timeouts.
// A 0s request disables the timeout and an unset request leaves Envoy's
// default, so in both cases a backendRequest is the only bound and is used
// as is.
func minTimeout(request, backendRequest *durationpb.Duration) *durationpb.Duration {
	if backendRequest == nil {
		return request
	}
	if request == nil || request.AsDuration() == 0 || request.AsDuration() > backendRequest.AsDuration() {
		return backendRequest
	}
	return request
}

// Sub L7 events that should be retried, see GEP 1731. Note that reset
// is absent as that includes situations when the state of the request
// is not known and retrying would be unsafe for non-idempotent requests.
var retryOnConnectionError = []string{"connect-failure", "reset-before-request", "refused-stream"}

// retryPolicy builds the Envoy retry policy of a retry stanza, or nil when
// the stanza disables retries.
func retryPolicy(retry *gatewayv1.HTTPRouteRetry) (*routev3.RetryPolicy, error) {
	attempts := ptr.Deref(retry.Attempts, 1)
	if attempts < 0 {
		return nil, fmt.Errorf("invalid retry.attempts %d", attempts)
	}
	// An explicit zero disables retries.
	if attempts == 0 {
		return nil, nil
	}

	conditions := slices.Clone(retryOnConnectionError)
	var codes []uint32
	for _, code := range retry.Codes {
		if code < 400 || code > 599 {
			return nil, fmt.Errorf("invalid retry.codes value %d", code)
		}
		codes = append(codes, uint32(code))
	}
	if len(codes) > 0 {
		conditions = append(conditions, "retriable-status-codes")
	}

	backoff, err := envoyDuration("retry.backoff", retry.Backoff)
	if err != nil {
		return nil, err
	}
	// backoff 0s keeps Envoy's default (25ms) so we need nil.
	backoff = zeroToNil(backoff)

	policy := &routev3.RetryPolicy{
		RetryOn:              strings.Join(conditions, ","),
		NumRetries:           wrapperspb.UInt32(uint32(attempts)),
		RetriableStatusCodes: codes,
	}
	if backoff != nil {
		policy.RetryBackOff = &routev3.RetryPolicy_RetryBackOff{BaseInterval: backoff}
	}
	return policy, nil
}

// translateHTTPRouteToEnvoyRoutes translates a full HTTPRoute into Envoy routes
// and the extra resources those routes depend on.
func translateHTTPRouteToEnvoyRoutes(
	httpRoute *gatewayv1.HTTPRoute,
	serviceLister corev1listers.ServiceLister,
	referenceGrantLister gatewaylistersv1.ReferenceGrantLister,
) routeTranslationResult {
	var result routeTranslationResult
	var droppedRuleMessages []string
	var invalidExtAuthMessages []string
	validRules := 0

	for ruleIndex, rule := range httpRoute.Spec.Rules {
		if unsupportedType, found := findUnsupportedFilter(rule.Filters); found {
			droppedRuleMessages = append(droppedRuleMessages,
				fmt.Sprintf("rule[%d] has unsupported filter type %q", ruleIndex, unsupportedType))
			continue
		}

		routeTimeout, ruleRetryPolicy, err := ruleTimeouts(rule.Timeouts, rule.Retry)
		if err != nil {
			droppedRuleMessages = append(droppedRuleMessages,
				fmt.Sprintf("rule[%d]: %s", ruleIndex, err.Error()))
			continue
		}

		var redirectAction *routev3.RedirectAction
		var headersToAdd []*corev3.HeaderValueOption
		var headersToRemove []string

		matches := rule.Matches
		if len(matches) == 0 {
			// A rule without matches matches everything.
			matches = []gatewayv1.HTTPRouteMatch{{}}
		}

		// GEP-1494: the authorization server has to be resolved before anything
		// else, because a rule that cannot be authorized must not be programmed.
		extAuth, extAuthErr := resolveRuleExternalAuth(httpRoute.Namespace, rule.Filters, serviceLister, referenceGrantLister)
		if extAuthErr != nil {
			var controllerErr *ControllerError
			reason := gatewayv1.RouteReasonBackendNotFound
			if errors.As(extAuthErr, &controllerErr) {
				reason = gatewayv1.RouteConditionReason(controllerErr.Reason)
			}
			cond := createNotResolvedCondition(reason, extAuthErr.Error(), httpRoute.Generation)
			result.resolvedRefsFailure = &cond
			invalidExtAuthMessages = append(invalidExtAuthMessages,
				fmt.Sprintf("rule[%d]: %s", ruleIndex, extAuthErr.Error()))

			// The rule still claims its matches, otherwise the request would
			// fall through to a lower precedence route that has no authorization.
			for matchIndex, match := range matches {
				envoyRoute, dropped := newEnvoyRoute(httpRoute, ruleIndex, matchIndex, match)
				if envoyRoute == nil {
					droppedRuleMessages = append(droppedRuleMessages, dropped)
					continue
				}
				envoyRoute.Action = directResponse(500)
				result.routes = append(result.routes, rankedRoute{route: envoyRoute, rank: rankOf(httpRoute, ruleIndex, matchIndex)})
			}
			continue
		}
		validRules++

		var extAuthPerRoute map[string]*anypb.Any
		if len(extAuth) > 0 {
			extAuthPerRoute = make(map[string]*anypb.Any, len(extAuth))
			if result.externalAuth == nil {
				result.externalAuth = make(map[string]*externalAuthResources)
			}
			for name, resources := range extAuth {
				result.externalAuth[name] = resources
				extAuthPerRoute[name] = enableExtAuthzPerRoute
			}
		}

		for _, filter := range rule.Filters {
			if filter.Type == gatewayv1.HTTPRouteFilterRequestRedirect && filter.RequestRedirect != nil {
				redirect := filter.RequestRedirect
				redirectAction = &routev3.RedirectAction{}

				if redirect.Hostname != nil {
					redirectAction.HostRedirect = string(*redirect.Hostname)
				}

				if redirect.StatusCode != nil {
					switch *redirect.StatusCode {
					case 301:
						redirectAction.ResponseCode = routev3.RedirectAction_MOVED_PERMANENTLY
					case 302:
						redirectAction.ResponseCode = routev3.RedirectAction_FOUND
					case 303:
						redirectAction.ResponseCode = routev3.RedirectAction_SEE_OTHER
					case 307:
						redirectAction.ResponseCode = routev3.RedirectAction_TEMPORARY_REDIRECT
					case 308:
						redirectAction.ResponseCode = routev3.RedirectAction_PERMANENT_REDIRECT
					default:
						redirectAction.ResponseCode = routev3.RedirectAction_MOVED_PERMANENTLY
					}
				} else {
					// The Gateway API spec defaults to a 302 redirect.
					// The corresponding Envoy enum is "FOUND".
					redirectAction.ResponseCode = routev3.RedirectAction_FOUND
				}

				break // Only one redirect filter is allowed per rule.
			}

			if filter.Type == gatewayv1.HTTPRouteFilterRequestHeaderModifier && filter.RequestHeaderModifier != nil {
				// Handle "set" actions (overwrite)
				for _, header := range filter.RequestHeaderModifier.Set {
					headersToAdd = append(headersToAdd, &corev3.HeaderValueOption{
						Header: &corev3.HeaderValue{
							Key:   string(header.Name),
							Value: header.Value,
						},
						// This tells Envoy to overwrite the header if it exists.
						AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
					})
				}

				// Handle "add" actions (append)
				for _, header := range filter.RequestHeaderModifier.Add {
					headersToAdd = append(headersToAdd, &corev3.HeaderValueOption{
						Header: &corev3.HeaderValue{
							Key:   string(header.Name),
							Value: header.Value,
						},
						// This tells Envoy to append the value if the header already exists.
						AppendAction: corev3.HeaderValueOption_APPEND_IF_EXISTS_OR_ADD,
					})
				}

				// Handle "remove" actions
				headersToRemove = append(headersToRemove, filter.RequestHeaderModifier.Remove...)
			}
		}

		for matchIndex, match := range matches {
			envoyRoute, dropped := newEnvoyRoute(httpRoute, ruleIndex, matchIndex, match)
			if envoyRoute == nil {
				droppedRuleMessages = append(droppedRuleMessages, dropped)
				continue
			}
			envoyRoute.RequestHeadersToAdd = headersToAdd
			envoyRoute.RequestHeadersToRemove = headersToRemove
			envoyRoute.TypedPerFilterConfig = extAuthPerRoute

			if redirectAction != nil {
				// If this is a redirect, set the Redirect action. No backends are needed.
				envoyRoute.Action = &routev3.Route_Redirect{
					Redirect: redirectAction,
				}
			} else {
				// Attempt to build the forwarding action and get valid backends.
				routeAction, validBackends, err := buildHTTPRouteAction(
					httpRoute.Namespace,
					rule.BackendRefs,
					serviceLister,
					referenceGrantLister,
				)
				var controllerErr *ControllerError
				var noBackendsErr *noEffectiveBackendsError
				switch {
				case errors.As(err, &noBackendsErr):
					envoyRoute.Action = directResponse(500)
				case errors.As(err, &controllerErr):
					cond := createNotResolvedCondition(gatewayv1.RouteConditionReason(controllerErr.Reason), controllerErr.Message, httpRoute.Generation)
					result.resolvedRefsFailure = &cond
					envoyRoute.Action = directResponse(500)
				default:
					result.backendRefs = append(result.backendRefs, validBackends...)
					routeAction.Timeout = routeTimeout
					routeAction.RetryPolicy = ruleRetryPolicy
					envoyRoute.Action = &routev3.Route_Route{
						Route: routeAction,
					}
				}
			}
			result.routes = append(result.routes, rankedRoute{route: envoyRoute, rank: rankOf(httpRoute, ruleIndex, matchIndex)})
		}
	}

	if len(droppedRuleMessages) > 0 && len(result.routes) == 0 {
		msg := fmt.Sprintf("no rules could be translated: %s", strings.Join(droppedRuleMessages, "; "))
		cond := createNotAcceptedCondition(gatewayv1.RouteReasonUnsupportedValue, msg, httpRoute.Generation)
		return routeTranslationResult{notAccepted: &cond}
	}

	if len(droppedRuleMessages) > 0 {
		msg := fmt.Sprintf("Dropped Rule(s): %s", strings.Join(droppedRuleMessages, "; "))
		cond := createPartiallyInvalidCondition(msg, httpRoute.Generation)
		result.partiallyInvalid = &cond
	} else if len(invalidExtAuthMessages) > 0 && validRules > 0 {
		// Some rules resolved and some did not: the route is still Accepted, but
		// the invalid ExternalAuth rules must be reported as PartiallyInvalid.
		msg := fmt.Sprintf("Dropped Rule(s): %s", strings.Join(invalidExtAuthMessages, "; "))
		cond := createPartiallyInvalidCondition(msg, httpRoute.Generation)
		result.partiallyInvalid = &cond
	}
	return result
}

// findUnsupportedFilter returns the first filter type in the list that is not
// implemented by this controller.
func findUnsupportedFilter(filters []gatewayv1.HTTPRouteFilter) (gatewayv1.HTTPRouteFilterType, bool) {
	for _, filter := range filters {
		switch filter.Type {
		case gatewayv1.HTTPRouteFilterRequestRedirect,
			gatewayv1.HTTPRouteFilterRequestHeaderModifier,
			gatewayv1.HTTPRouteFilterExternalAuth:
		default:
			return filter.Type, true
		}
	}
	return "", false
}

// buildHTTPRouteAction returns an action, a list of *valid* BackendRefs, and a structured error.
func buildHTTPRouteAction(namespace string, backendRefs []gatewayv1.HTTPBackendRef, serviceLister corev1listers.ServiceLister, referenceGrantLister gatewaylistersv1.ReferenceGrantLister) (*routev3.RouteAction, []gatewayv1.BackendRef, error) {
	weightedClusters := &routev3.WeightedCluster{}
	var validBackendRefs []gatewayv1.BackendRef

	for _, httpBackendRef := range backendRefs {
		backendRef := httpBackendRef.BackendRef

		ns := namespace
		if backendRef.Namespace != nil {
			ns = string(*backendRef.Namespace)
		}

		// If it's a cross-namespace reference, we must check for a ReferenceGrant.
		if ns != namespace {
			from := gatewayv1.ReferenceGrantFrom{
				Group:     gatewayv1.GroupName,
				Kind:      "HTTPRoute",
				Namespace: gatewayv1.Namespace(namespace),
			}
			to := gatewayv1.ReferenceGrantTo{
				Group: "", // Core group for Service
				Kind:  "Service",
				Name:  &backendRef.Name,
			}

			if !isCrossNamespaceRefAllowed(from, to, ns, referenceGrantLister) {
				// The reference is not permitted.
				return nil, nil, &ControllerError{
					Reason:  string(gatewayv1.RouteReasonRefNotPermitted),
					Message: "permission error",
				}
			}
		}

		if _, err := serviceLister.Services(ns).Get(string(backendRef.Name)); err != nil {
			return nil, nil, &ControllerError{
				Reason:  string(gatewayv1.RouteReasonBackendNotFound),
				Message: "backend not found",
			}
		}
		clusterName, err := backendRefToClusterName(namespace, backendRef)
		if err != nil {
			return nil, nil, err
		}

		weight := int32(1)
		if httpBackendRef.Weight != nil {
			weight = *httpBackendRef.Weight
		}
		if weight == 0 {
			continue
		}
		validBackendRefs = append(validBackendRefs, backendRef)
		weightedClusters.Clusters = append(weightedClusters.Clusters, &routev3.WeightedCluster_ClusterWeight{
			Name:   clusterName,
			Weight: &wrapperspb.UInt32Value{Value: uint32(weight)},
		})
	}

	if len(weightedClusters.Clusters) == 0 {
		return nil, nil, &noEffectiveBackendsError{}
	}

	var action *routev3.RouteAction
	if len(weightedClusters.Clusters) == 1 {
		action = &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_Cluster{Cluster: weightedClusters.Clusters[0].Name}}
	} else {
		action = &routev3.RouteAction{ClusterSpecifier: &routev3.RouteAction_WeightedClusters{WeightedClusters: weightedClusters}}
	}

	return action, validBackendRefs, nil
}

// translateHTTPRouteMatch translates a Gateway API HTTPRouteMatch into an Envoy RouteMatch.
// It returns the result and a condition indicating success or failure.
func translateHTTPRouteMatch(match gatewayv1.HTTPRouteMatch, generation int64) (*routev3.RouteMatch, *string) {
	routeMatch := &routev3.RouteMatch{}

	if match.Path != nil {
		pathType := gatewayv1.PathMatchPathPrefix
		if match.Path.Type != nil {
			pathType = *match.Path.Type
		}
		if match.Path.Value == nil {
			msg := "path match value cannot be nil"
			return nil, &msg
		}
		pathValue := *match.Path.Value

		switch pathType {
		case gatewayv1.PathMatchExact:
			routeMatch.PathSpecifier = &routev3.RouteMatch_Path{Path: pathValue}
		case gatewayv1.PathMatchPathPrefix:
			if pathValue == "/" {
				routeMatch.PathSpecifier = &routev3.RouteMatch_Prefix{Prefix: "/"}
			} else {
				path := strings.TrimSuffix(pathValue, "/")
				routeMatch.PathSpecifier = &routev3.RouteMatch_PathSeparatedPrefix{PathSeparatedPrefix: path}
			}
		case gatewayv1.PathMatchRegularExpression:
			routeMatch.PathSpecifier = &routev3.RouteMatch_SafeRegex{
				SafeRegex: &matcherv3.RegexMatcher{
					Regex: pathValue,
				},
			}
		default:
			msg := fmt.Sprintf("unsupported path match type: %s", pathType)
			return nil, &msg
		}
	} else {
		// As per Gateway API spec, a nil path match defaults to matching everything.
		routeMatch.PathSpecifier = &routev3.RouteMatch_Prefix{Prefix: "/"}
	}

	// Translate Header Matches
	for _, headerMatch := range match.Headers {
		headerMatcher := &routev3.HeaderMatcher{
			Name: string(headerMatch.Name),
		}
		matchType := gatewayv1.HeaderMatchExact
		if headerMatch.Type != nil {
			matchType = *headerMatch.Type
		}

		switch matchType {
		case gatewayv1.HeaderMatchExact:
			headerMatcher.HeaderMatchSpecifier = &routev3.HeaderMatcher_StringMatch{
				StringMatch: &matcherv3.StringMatcher{
					MatchPattern: &matcherv3.StringMatcher_Exact{Exact: headerMatch.Value},
				},
			}
		case gatewayv1.HeaderMatchRegularExpression:
			headerMatcher.HeaderMatchSpecifier = &routev3.HeaderMatcher_StringMatch{
				StringMatch: &matcherv3.StringMatcher{
					MatchPattern: &matcherv3.StringMatcher_SafeRegex{
						SafeRegex: &matcherv3.RegexMatcher{
							Regex: headerMatch.Value,
						},
					},
				},
			}
		default:
			msg := fmt.Sprintf("unsupported header match type: %s", matchType)
			return nil, &msg
		}
		routeMatch.Headers = append(routeMatch.Headers, headerMatcher)
	}

	// Translate Query Parameter Matches
	for _, queryMatch := range match.QueryParams {
		// Gateway API only supports "Exact" match for query parameters.
		queryMatcher := &routev3.QueryParameterMatcher{
			Name: string(queryMatch.Name),
			QueryParameterMatchSpecifier: &routev3.QueryParameterMatcher_StringMatch{
				StringMatch: &matcherv3.StringMatcher{
					MatchPattern: &matcherv3.StringMatcher_Exact{Exact: queryMatch.Value},
				},
			},
		}
		routeMatch.QueryParameters = append(routeMatch.QueryParameters, queryMatcher)
	}

	// If all translations were successful, return the final object.
	return routeMatch, nil
}

func createResolvedCondition(generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               string(gatewayv1.RouteConditionResolvedRefs),
		Status:             metav1.ConditionTrue,
		Reason:             string(gatewayv1.RouteReasonResolvedRefs),
		Message:            "All references resolved",
		ObservedGeneration: generation,
	}
}

func createNotAcceptedCondition(reason gatewayv1.RouteConditionReason, message string, generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               string(gatewayv1.RouteConditionAccepted),
		Status:             metav1.ConditionFalse,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: generation,
	}
}

func createNotResolvedCondition(reason gatewayv1.RouteConditionReason, message string, generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               string(gatewayv1.RouteConditionResolvedRefs),
		Status:             metav1.ConditionFalse,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: generation,
	}
}

func createPartiallyInvalidCondition(message string, generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               string(gatewayv1.RouteConditionPartiallyInvalid),
		Status:             metav1.ConditionTrue,
		Reason:             string(gatewayv1.RouteReasonUnsupportedValue),
		Message:            message,
		ObservedGeneration: generation,
	}
}

// orderRoutes returns the Envoy routes of one virtual host in Gateway API
// precedence order. It is the single owner of route ordering: match
// precedence first, ties broken by the routes' ranks. The order is total, so
// the result does not depend on the order the routes were collected in.
func orderRoutes(routes []rankedRoute) []*routev3.Route {
	slices.SortFunc(routes, func(a, b rankedRoute) int {
		if c := compareMatchPrecedence(a.route.GetMatch(), b.route.GetMatch()); c != 0 {
			return c
		}
		return a.rank.compare(b.rank)
	})
	ordered := make([]*routev3.Route, 0, len(routes))
	for _, rr := range routes {
		ordered = append(ordered, rr.route)
	}
	return ordered
}

// compareMatchPrecedence orders Envoy route matches by Gateway API match
// precedence. Envoy picks the first matching route, so higher precedence
// means sorting earlier.
func compareMatchPrecedence(matchA, matchB *routev3.RouteMatch) int {
	// The catch-all match has the lowest precedence of all: always last.
	if c := compareBool(isCatchAll(matchA), isCatchAll(matchB)); c != 0 {
		return c
	}
	// Precedence rule 1: an exact path match beats any other path match.
	if c := compareBool(matchB.GetPath() != "", matchA.GetPath() != ""); c != 0 {
		return c
	}
	// Precedence rule 2: the longer path wins.
	if c := cmp.Compare(len(getPathMatchValue(matchB)), len(getPathMatchValue(matchA))); c != 0 {
		return c
	}
	// Precedence rule 3: more header matches win.
	if c := cmp.Compare(len(matchB.GetHeaders()), len(matchA.GetHeaders())); c != 0 {
		return c
	}
	// Precedence rule 4: more query parameter matches win.
	return cmp.Compare(len(matchB.GetQueryParameters()), len(matchA.GetQueryParameters()))
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	default:
		return 1
	}
}

// getPathMatchValue is a helper to extract the path string for comparison.
func getPathMatchValue(match *routev3.RouteMatch) string {
	if match.GetPath() != "" {
		return match.GetPath()
	}
	if match.GetPrefix() != "" {
		return match.GetPrefix()
	}
	if match.GetPathSeparatedPrefix() != "" {
		return match.GetPathSeparatedPrefix()
	}
	if sr := match.GetSafeRegex(); sr != nil { // Regex Match (used for other PathPrefix)
		// This correctly handles the output of translateHTTPRouteMatch.
		regex := sr.GetRegex()
		// Remove the trailing regex that matches subpaths.
		path := strings.TrimSuffix(regex, "(/.*)?")
		// Remove the quoting added by regexp.QuoteMeta.
		path = strings.ReplaceAll(path, `\`, "")
		return path
	}
	return ""
}

// isCatchAll determines if a route match is a generic "catch-all" rule.
// A catch-all matches all paths ("/") and has no other specific conditions.
func isCatchAll(match *routev3.RouteMatch) bool {
	if match == nil {
		return false
	}
	// It's a catch-all if the path match is for "/" AND there are no other constraints.
	isRootPrefix := match.GetPrefix() == "/"
	hasNoHeaders := len(match.GetHeaders()) == 0
	hasNoParams := len(match.GetQueryParameters()) == 0

	return isRootPrefix && hasNoHeaders && hasNoParams
}
