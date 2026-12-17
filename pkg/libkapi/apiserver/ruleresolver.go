package apiserver

import (
	"context"

	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
)

// ruleResolverFor returns authz itself if it can enumerate its own rules
// (e.g. the default always-allow authorizer), or incompleteRuleResolver
// otherwise (e.g. the RBAC/admin union, or a caller-supplied WithAuthorizer).
// SelfSubjectRulesReview dereferences its resolver on every request, so it
// must never be nil.
func ruleResolverFor(authz authorizer.Authorizer) authorizer.RuleResolver {
	resolver, ok := authz.(authorizer.RuleResolver)
	if ok {
		return resolver
	}

	return incompleteRuleResolver{}
}

// incompleteRuleResolver reports no rules and marks the result incomplete -
// the same contract upstream's webhook authorizer uses when it can't
// enumerate rules, telling clients like `kubectl auth can-i --list` that the
// list may be missing entries rather than claiming the user can do nothing.
type incompleteRuleResolver struct{}

func (incompleteRuleResolver) RulesFor(
	_ context.Context,
	_ user.Info,
	_ string,
) ([]authorizer.ResourceRuleInfo, []authorizer.NonResourceRuleInfo, bool, error) {
	return nil, nil, true, nil
}
