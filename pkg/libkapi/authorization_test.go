package libkapi_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/kubernetes"

	"github.com/kommodity-io/kommodity/pkg/libkapi"
)

const (
	accessReviewAdminToken = "access-review-admin-token"
	accessReviewNamespace  = "default"
)

// TestServerServesAccessReviews checks that authorization.k8s.io/v1 is wired
// against the default always-allow authorizer, which can also enumerate its
// own rules, so SelfSubjectRulesReview returns a complete answer.
func TestServerServesAccessReviews(t *testing.T) {
	t.Parallel()

	restConfig := startTestServer(t, "access-reviews.db")

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	ctx := context.Background()

	review, err := kubeClient.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx,
		newSelfSubjectAccessReview(), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.True(t, review.Status.Allowed, "always-allow authorizer should allow the request")

	rules, err := kubeClient.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx,
		newSelfSubjectRulesReview(), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.False(t, rules.Status.Incomplete, "always-allow authorizer can enumerate its own rules")
	assert.NotEmpty(t, rules.Status.ResourceRules)
}

// TestServerAccessReviewsUseServerAuthorizer checks that the access reviews
// consult the server's actual authorizer rather than a default of their own:
// with WithAdminAuthorizer, a SubjectAccessReview for an admin-group member
// is allowed, one for anybody else is denied, and SelfSubjectRulesReview -
// which the admin authorizer can't answer - reports an incomplete result
// instead of failing.
func TestServerAccessReviewsUseServerAuthorizer(t *testing.T) {
	t.Parallel()

	admin := &user.DefaultInfo{Name: "access-review-admin", Groups: []string{testAdminGroups}}

	restConfig := startTestServer(t, "access-reviews-admin.db",
		libkapi.WithAuthenticator(staticTokenAuthenticator(accessReviewAdminToken, admin)),
		libkapi.WithAdminAuthorizer(libkapi.AdminAuthorizerConfig{AdminGroups: testAdminGroups}),
	)
	restConfig.BearerToken = accessReviewAdminToken

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	ctx := context.Background()

	allowed, err := kubeClient.AuthorizationV1().SubjectAccessReviews().Create(ctx,
		newSubjectAccessReview(admin.Name, admin.Groups), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.True(t, allowed.Status.Allowed, "admin-group member should be allowed")

	denied, err := kubeClient.AuthorizationV1().SubjectAccessReviews().Create(ctx,
		newSubjectAccessReview("not-an-admin", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.False(t, denied.Status.Allowed, "user outside the admin group should be denied")

	rules, err := kubeClient.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx,
		newSelfSubjectRulesReview(), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.True(t, rules.Status.Incomplete, "admin authorizer can't enumerate rules, so the result must be incomplete")
}

func newSelfSubjectAccessReview() *authorizationv1.SelfSubjectAccessReview {
	return &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: newConfigMapGetAttributes(),
		},
	}
}

func newSubjectAccessReview(name string, groups []string) *authorizationv1.SubjectAccessReview {
	return &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               name,
			Groups:             groups,
			ResourceAttributes: newConfigMapGetAttributes(),
		},
	}
}

func newSelfSubjectRulesReview() *authorizationv1.SelfSubjectRulesReview {
	return &authorizationv1.SelfSubjectRulesReview{
		Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: accessReviewNamespace},
	}
}

func newConfigMapGetAttributes() *authorizationv1.ResourceAttributes {
	return &authorizationv1.ResourceAttributes{
		Namespace: accessReviewNamespace,
		Verb:      "get",
		Resource:  "configmaps",
	}
}
