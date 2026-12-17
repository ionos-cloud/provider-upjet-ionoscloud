package main

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	xpextv1alpha1 "github.com/crossplane/crossplane/apis/v2/apiextensions/v1alpha1"
	authv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type errRESTMapper struct {
	meta.RESTMapper
	err error
}

func (m errRESTMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}

func TestSafeStartEnabled(t *testing.T) {
	errBoom := errors.New("boom")
	withMRDs := meta.NewDefaultRESTMapper([]schema.GroupVersion{xpextv1alpha1.SchemeGroupVersion})
	withMRDs.Add(xpextv1alpha1.ManagedResourceDefinitionGroupVersionKind, meta.RESTScopeRoot)
	withoutMRDs := meta.NewDefaultRESTMapper(nil)

	cases := map[string]struct {
		deniedReviews int
		reviewErr     error
		mapper        meta.RESTMapper
		want          bool
		wantErr       error
		wantReviews   int // 0: the provider must have kept polling
	}{
		"AllowedRightAway": {
			mapper:      errRESTMapper{err: errBoom},
			want:        true,
			wantReviews: 3,
		},
		"CrossplaneV1StartsWithoutWaiting": {
			deniedReviews: math.MaxInt,
			mapper:        withoutMRDs,
			wantReviews:   1,
		},
		"CrossplaneV2WaitsForAccess": {
			deniedReviews: 2,
			mapper:        withMRDs,
			want:          true,
			wantReviews:   5,
		},
		"CrossplaneV2AccessNeverGranted": {
			deniedReviews: math.MaxInt,
			mapper:        withMRDs,
		},
		"ReviewFails": {
			reviewErr:   errBoom,
			mapper:      withMRDs,
			wantErr:     errBoom,
			wantReviews: 1,
		},
		"DiscoveryFails": {
			deniedReviews: math.MaxInt,
			mapper:        errRESTMapper{err: errBoom},
			wantErr:       errBoom,
			wantReviews:   1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			reviews := 0
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					sar, ok := obj.(*authv1.SelfSubjectAccessReview)
					if !ok {
						t.Fatalf("unexpected object created: %T", obj)
					}
					reviews++
					if tc.reviewErr != nil {
						return tc.reviewErr
					}
					sar.Status.Allowed = reviews > tc.deniedReviews
					return nil
				},
			}).Build()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()

			got, err := safeStartEnabled(ctx, c, tc.mapper, logging.NewNopLogger(), 5*time.Millisecond)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("safeStartEnabled() error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("safeStartEnabled() = %t, want %t", got, tc.want)
			}
			switch {
			case tc.wantReviews == 0 && reviews < 2:
				t.Errorf("access reviews = %d, want the provider to keep polling", reviews)
			case tc.wantReviews != 0 && reviews != tc.wantReviews:
				t.Errorf("access reviews = %d, want %d", reviews, tc.wantReviews)
			}
		})
	}
}

func TestCanWatchCRDs(t *testing.T) {
	errBoom := errors.New("boom")
	allVerbs := []string{"get", "list", "watch"}

	cases := map[string]struct {
		deniedVerb string
		createErr  error
		want       bool
		wantErr    error
		wantVerbs  []string
	}{
		"AllVerbsAllowed": {
			want:      true,
			wantVerbs: allVerbs,
		},
		"WatchDenied": {
			deniedVerb: "watch",
			wantVerbs:  allVerbs,
		},
		"GetDeniedStopsReviewing": {
			deniedVerb: "get",
			wantVerbs:  allVerbs[:1],
		},
		"ReviewFails": {
			createErr: errBoom,
			wantErr:   errBoom,
			wantVerbs: allVerbs[:1],
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var reviewed []string
			c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					sar, ok := obj.(*authv1.SelfSubjectAccessReview)
					if !ok {
						t.Fatalf("unexpected object created: %T", obj)
					}
					ra := sar.Spec.ResourceAttributes
					if ra == nil || ra.Group != "apiextensions.k8s.io" || ra.Resource != "customresourcedefinitions" {
						t.Fatalf("unexpected resource attributes: %+v", ra)
					}
					reviewed = append(reviewed, ra.Verb)
					if tc.createErr != nil {
						return tc.createErr
					}
					sar.Status.Allowed = ra.Verb != tc.deniedVerb
					return nil
				},
			}).Build()

			got, err := canWatchCRDs(context.Background(), c)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("canWatchCRDs() error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("canWatchCRDs() = %t, want %t", got, tc.want)
			}
			if !slices.Equal(reviewed, tc.wantVerbs) {
				t.Errorf("reviewed verbs = %v, want %v", reviewed, tc.wantVerbs)
			}
		})
	}
}
