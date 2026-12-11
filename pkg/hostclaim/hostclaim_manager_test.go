/*
Copyright 2025 The Metal3 Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package hostclaim

import (
	"context"
	"errors"
	"testing"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/metal3-io/baremetal-operator/internal/testutil"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// setupSchemes configures schemes.
func setupScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}

	if err := metal3api.AddToScheme(scheme); err != nil {
		panic(err)
	}

	return scheme
}

var _ = Describe("HostClaim manager", func() {
	var defaultConsumerRef = corev1.ObjectReference{
		Name:       HostclaimName,
		Namespace:  HostclaimNamespace,
		Kind:       HostClaimKind,
		APIVersion: metal3api.GroupVersion.String(),
	}

	var (
		defaultImage = metal3api.Image{URL: "url"}
	)

	type testCaseChooseBMH struct {
		HostClaim          *metal3api.HostClaim
		HostDeployPolicies []*metal3api.HostDeployPolicy
		BareMetalHosts     []*metal3api.BareMetalHost
		Namespaces         []*corev1.Namespace
		ExpectedBmhName    string
		ExpectRequeue      bool
		ExpectFail         bool
	}

	var (
		hcNs                    = NewNamespace(HostclaimNamespace).Build()
		ns1                     = NewNamespace("ns1").Build()
		ns2                     = NewNamespace("ns2").Build()
		hcNsLabelled            = NewNamespace(HostclaimNamespace).SetLabels(map[string]string{"l": "v"}).Build()
		defaultBmhLabels        = map[string]string{"default-selector": "default-value"}
		defaultFailureBmhLabels = map[string]string{"default-selector": "default-value", "infrastructure.cluster.x-k8s.io/failure-domain": "zone"}
		bmhns1                  = NewBaremetalhost("bmh1", "ns1", metal3api.StateAvailable).SetLabels(defaultBmhLabels).Build()
		bmhns2                  = NewBaremetalhost("bmh2", "ns2", metal3api.StateAvailable).SetLabels(defaultBmhLabels).Build()
		bmh2ns1FailureDomain    = NewBaremetalhost("bmh2", "ns1", metal3api.StateAvailable).SetLabels(defaultFailureBmhLabels).Build()
		bmhns1BadLabel          = NewBaremetalhost("nolabel-bmh1", "ns1", metal3api.StateAvailable).Build()
		bmhns1NotAvail          = NewBaremetalhost("notavail-bmh1", "ns1", metal3api.StateRegistering).SetLabels(defaultBmhLabels).Build()
		bmhns1Paused            = NewBaremetalhost("paused-bmh1", "ns1", metal3api.StateRegistering).SetLabels(defaultBmhLabels).
					SetAnnotations(map[string]string{metal3api.PausedAnnotation: PausedAnnotationValue}).Build()
		bmhns1Consumed = NewBaremetalhost(
			"bmh-consumed", "ns1", metal3api.StateAvailable).SetLabels(defaultBmhLabels).
			SetConsumerRef(corev1.ObjectReference{Kind: HostClaimKind, Namespace: HostclaimNamespace,
				APIVersion: metal3api.GroupVersion.String(), Name: HostclaimName}).Build()
		bmhns1ConsOther = NewBaremetalhost(
			"bmh-cons-other", "ns1", metal3api.StateAvailable).SetLabels(defaultBmhLabels).
			SetConsumerRef(corev1.ObjectReference{Kind: HostClaimKind, Namespace: HostclaimNamespace,
				APIVersion: metal3api.GroupVersion.String(), Name: "other"}).Build()
	)

	DescribeTable("Test chooseBMH",
		func(tc testCaseChooseBMH) {
			objects := []client.Object{}
			objects = append(objects, tc.HostClaim)
			if tc.Namespaces != nil {
				for _, obj := range tc.Namespaces {
					objects = append(objects, obj)
				}
			}
			if tc.HostDeployPolicies != nil {
				for _, obj := range tc.HostDeployPolicies {
					objects = append(objects, obj)
				}
			}
			if tc.BareMetalHosts != nil {
				for _, obj := range tc.BareMetalHosts {
					objects = append(objects, obj)
					objects = append(objects, NewHardwareData(obj).Build())
				}
			}
			fakeClient := fake.NewClientBuilder().WithScheme(setupScheme()).WithObjects(objects...).Build()
			hostMgr, ok := NewManager(fakeClient, GinkgoLogr, tc.HostClaim, fakeClient).(*Manager)
			Expect(ok).To(BeTrue())
			bmh, err := hostMgr.chooseBMH(context.TODO())
			if tc.ExpectedBmhName == "" {
				Expect(bmh).To(BeNil())
				if tc.ExpectFail {
					Expect(err).To(HaveOccurred())
					var requeueAfterError RequeueAfterError
					Expect(errors.As(err, &requeueAfterError)).To(BeFalse())
				} else if tc.ExpectRequeue {
					Expect(err).To(HaveOccurred())
					var requeueAfterError RequeueAfterError
					Expect(errors.As(err, &requeueAfterError)).To(BeTrue())
				} else {
					Expect(errors.Is(err, ErrNoAvailableBMH)).To(BeTrue())
				}
			} else {
				Expect(err).NotTo(HaveOccurred())
				Expect(bmh).NotTo(BeNil())
				Expect(bmh.Name).To(Equal(tc.ExpectedBmhName))
			}
		},
		Entry("no policies", testCaseChooseBMH{
			HostClaim:      NewHostclaim(HostclaimName).Build(),
			Namespaces:     []*corev1.Namespace{hcNs, ns1, ns2},
			BareMetalHosts: []*metal3api.BareMetalHost{bmhns1, bmhns2},
		}),
		Entry("bad namespace name", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1, ns2},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{"otherNs"}).Build()},
			BareMetalHosts: []*metal3api.BareMetalHost{bmhns1, bmhns2},
		}),
		Entry("with policy in ns1", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1, ns2},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns2},
			ExpectedBmhName: "bmh1",
		}),
		Entry("HostClaim targets ns1 (positive)", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).SetTargetNamespace("ns1").Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1, ns2},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build(),
				NewHostdeploypolicy("hdp", "ns2").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns2},
			ExpectedBmhName: "bmh1",
		}),
		Entry("HostClaim targets ns1 (negative)", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).SetTargetNamespace("ns1").Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1, ns2},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build(),
				NewHostdeploypolicy("hdp", "ns2").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts: []*metal3api.BareMetalHost{bmhns2},
		}),
		Entry("with criteriums (positive)", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).SetLabelSelector(map[string]string{"default-selector": "default-value"}).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns1BadLabel, bmhns1ConsOther, bmhns1NotAvail, bmhns1Paused},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with criteriums (negative)", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).SetLabelSelector(map[string]string{"default-selector": "default-value"}).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts: []*metal3api.BareMetalHost{bmhns1BadLabel, bmhns1ConsOther, bmhns1NotAvail, bmhns1Paused},
		}),
		Entry("with bad label value", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).SetLabelSelector(map[string]string{"default-selector": "other-value"}).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns1BadLabel, bmhns1ConsOther, bmhns1NotAvail, bmhns1Paused},
			ExpectedBmhName: "",
		}),
		Entry("with eroneous labels", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).SetLabelSelector(map[string]string{"*/123": "default-value"}).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts: []*metal3api.BareMetalHost{bmhns1BadLabel, bmhns1ConsOther, bmhns1NotAvail, bmhns1Paused},
			ExpectFail:     true,
		}),
		Entry("with consumerRef", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1Consumed, bmhns1, bmhns1ConsOther},
			ExpectedBmhName: "bmh-consumed",
		}),
		Entry("with expr (positive)", testCaseChooseBMH{
			HostClaim: NewHostclaim(HostclaimName).SetMatchExpressions(
				[]metal3api.HostSelectorRequirement{{
					Key: "default-selector", Values: []string{"other", "default-value"},
					Operator: selection.In}}).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns1BadLabel, bmhns1ConsOther, bmhns1NotAvail},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with labeled hostclaim namespace", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNsLabelled, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptLabels([]metal3api.NameValuePair{{Name: "l", Value: "v"}}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns2},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with labeled hostclaim namespace (bad label)", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNsLabelled, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptLabels([]metal3api.NameValuePair{{Name: "l", Value: "w"}}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns2},
			ExpectedBmhName: "",
		}),
		Entry("with labeled hostclaim namespace (negative)", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptLabels([]metal3api.NameValuePair{{Name: "l", Value: "v"}}).Build()},
			BareMetalHosts: []*metal3api.BareMetalHost{bmhns1, bmhns2},
		}),
		Entry("with regexp on hostclaim namespace", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNsLabelled, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("hc.*").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns2},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with bad regexp on hostclaim namespace", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNsLabelled, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("hc[").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmhns2},
			ExpectedBmhName: "",
			ExpectFail:      true,
		}),
		Entry("with regexp matching exact namespace", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).InNamespace("prod").Build(),
			Namespaces: []*corev1.Namespace{NewNamespace("prod").Build(), ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("prod").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with regexp should not match namespace with extra prefix", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).InNamespace("not-prod").Build(),
			Namespaces: []*corev1.Namespace{NewNamespace("not-prod").Build(), ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("prod").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with regexp should not match namespace with extra suffix", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).InNamespace("production").Build(),
			Namespaces: []*corev1.Namespace{NewNamespace("production").Build(), ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("prod").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with regexp should not match unrelated namespace containing substring", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).InNamespace("reproduce").Build(),
			Namespaces: []*corev1.Namespace{NewNamespace("reproduce").Build(), ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("prod").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with regexp anchored full match", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).InNamespace("prod").Build(),
			Namespaces: []*corev1.Namespace{NewNamespace("prod").Build(), ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("^prod$").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with regexp anchored partial match (positive)", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).InNamespace("production").Build(),
			Namespaces: []*corev1.Namespace{NewNamespace("production").Build(), ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("^prod.*$").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1},
			ExpectedBmhName: "bmh1",
		}),
		Entry("with regexp anchored partial match should not match different prefix", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).InNamespace("reproduce").Build(),
			Namespaces: []*corev1.Namespace{NewNamespace("reproduce").Build(), ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptRegexp("^prod.*$").Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1},
			ExpectedBmhName: "",
		}),
		Entry("with Failure Domain (available bmh)", testCaseChooseBMH{
			HostClaim: NewHostclaim(HostclaimName).
				SetLabelSelector(map[string]string{"default-selector": "default-value"}).
				SetFailureDomain("zone").Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1, bmh2ns1FailureDomain},
			ExpectedBmhName: "bmh2",
		}),
		Entry("with Failure Domain (no available bmh in zone)", testCaseChooseBMH{
			HostClaim: NewHostclaim(HostclaimName).
				SetLabelSelector(map[string]string{"default-selector": "default-value"}).
				SetFailureDomain("zone").Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).Build()},
			BareMetalHosts:  []*metal3api.BareMetalHost{bmhns1},
			ExpectedBmhName: "bmh1",
		}),
		Entry("ignores HostDeployPolicy being deleted", testCaseChooseBMH{
			HostClaim:  NewHostclaim(HostclaimName).Build(),
			Namespaces: []*corev1.Namespace{hcNs, ns1},
			HostDeployPolicies: []*metal3api.HostDeployPolicy{
				NewHostdeploypolicy("hdp", "ns1").AcceptNames([]string{HostclaimNamespace}).AddFinalizer().MarkDeleted().Build()},
			BareMetalHosts: []*metal3api.BareMetalHost{bmhns1, bmhns2},
		}),
	)

	type testCaseAssociate struct {
		HostClaim     *metal3api.HostClaim
		ExpectFails   bool
		ExpectRequeue bool
		ExpectBlocked bool
	}

	It("test hide conflict error",
		func() {
			ctx := context.TODO()
			bmh := NewBaremetalhost("bmh", "ns", metal3api.StateAvailable).Build()
			oldBmh := bmh.DeepCopy()
			fakeClient := fake.NewClientBuilder().WithScheme(setupScheme()).WithObjects(bmh).Build()
			bmh.Spec.Description = "v0"
			err := fakeClient.Update(ctx, bmh)
			Expect(err).NotTo(HaveOccurred())
			helper, err := patch.NewHelper(bmh, fakeClient)
			Expect(err).NotTo(HaveOccurred())
			bmh.Spec.Description = "v1"
			err = hideConflictError(helper.Patch(ctx, bmh))
			Expect(err).NotTo(HaveOccurred(), "Patch succeeds")
			helper, err = patch.NewHelper(oldBmh, fakeClient)
			Expect(err).NotTo(HaveOccurred())
			oldBmh.ResourceVersion = "234"
			oldBmh.Spec.Description = "v2"
			err = hideConflictError(helper.Patch(ctx, oldBmh))
			Expect(err).To(HaveOccurred(), "Conflict error becomes requeue")
			var requeueAfterError RequeueAfterError
			Expect(errors.As(err, &requeueAfterError)).To(BeTrue())
		})

	DescribeTable("test Associate",
		func(tc testCaseAssociate) {
			sec := NewSecret("sec-user-data", HostclaimNamespace).SetData(map[string][]byte{"user-data": []byte("v")}).Build()
			bmh := NewBaremetalhost("bmh", "ns", metal3api.StateAvailable).Build()
			objects := []client.Object{
				tc.HostClaim, bmh, sec,
				NewHostdeploypolicy("hdp", "ns").AcceptNames([]string{HostclaimNamespace}).Build(),
				NewNamespace("hcNs").Build(), NewNamespace("ns").Build(),
			}
			// We patch the status during associate to set the annotation.
			fakeClient := fake.NewClientBuilder().WithScheme(setupScheme()).WithObjects(objects...).WithStatusSubresource(tc.HostClaim).Build()
			hostMgr := NewManager(fakeClient, GinkgoLogr, tc.HostClaim, fakeClient)
			err := hostMgr.Associate(context.TODO())
			if tc.ExpectFails {
				Expect(err).To(HaveOccurred())
				var requeueAfterError RequeueAfterError
				Expect(errors.As(err, &requeueAfterError)).To(Equal(tc.ExpectRequeue))
				if tc.ExpectBlocked {
					assoc := conditions.Get(tc.HostClaim, metal3api.AssociatedCondition)
					Expect(assoc).NotTo(BeNil())
					Expect(assoc.Status).To(Equal(metav1.ConditionFalse))
					Expect(assoc.Reason).To(Equal(metal3api.UnexpectedDisassociationReason))
					Expect(tc.HostClaim.Status.BareMetalHost).To(BeNil())
				}
				return
			}
			Expect(err).NotTo(HaveOccurred())
			updatedBmh := &metal3api.BareMetalHost{}
			getErr := fakeClient.Get(context.TODO(), client.ObjectKeyFromObject(bmh), updatedBmh)
			Expect(getErr).NotTo(HaveOccurred())
			Expect(updatedBmh.Spec.ConsumerRef).ToNot(BeNil())
			Expect(updatedBmh.Spec.ConsumerRef.Name).To(Equal(tc.HostClaim.Name))
			Expect(updatedBmh.Spec.ConsumerRef.Namespace).To(Equal(tc.HostClaim.Namespace))
			Expect(tc.HostClaim.Status.BareMetalHost).ToNot(BeNil())
			Expect(tc.HostClaim.Status.BareMetalHost.Name).To(Equal(bmh.Name))
			Expect(tc.HostClaim.Status.BareMetalHost.Namespace).To(Equal(bmh.Namespace))
		},
		Entry("Regular case", testCaseAssociate{
			HostClaim: NewHostclaim(HostclaimName).SetImage(defaultImage).SetUserData("sec-user-data").Build(),
		}),
		Entry("Bad Selector, True failure", testCaseAssociate{
			HostClaim: NewHostclaim(HostclaimName).
				SetMatchExpressions([]metal3api.HostSelectorRequirement{{
					Key: "k", Operator: selection.Exists, Values: []string{"a", "b"}}}).Build(),
			ExpectFails: true,
		}),
		Entry("Incompatible selector", testCaseAssociate{
			HostClaim: NewHostclaim(HostclaimName).
				SetMatchExpressions([]metal3api.HostSelectorRequirement{{
					Key: "k", Operator: selection.Exists, Values: []string{}}}).Build(),
			ExpectFails:   true,
			ExpectRequeue: true,
		}),
		Entry("Blocked by DisassociatedLabel", testCaseAssociate{
			HostClaim: NewHostclaim(HostclaimName).
				SetLabels(map[string]string{metal3api.DisassociatedLabel: "true"}).Build(),
			ExpectFails:   true,
			ExpectRequeue: true,
			ExpectBlocked: true,
		}),
		Entry("Label cleared, residual UnexpectedDisassociation condition: rebinds", testCaseAssociate{
			HostClaim: NewHostclaim(HostclaimName).SetImage(defaultImage).SetUserData("sec-user-data").
				SetCondition(metal3api.AssociatedCondition, false, metal3api.UnexpectedDisassociationReason).Build(),
		}),
		Entry("Auto-recover policy, unlabeled: rebinds", testCaseAssociate{
			HostClaim: NewHostclaim(HostclaimName).SetImage(defaultImage).SetUserData("sec-user-data").
				SetDisassociationPolicy(metal3api.DisassociationPolicyAutoRecover).Build(),
		}),
	)

	type testCaseSetBMHSpec struct {
		SetImage         bool
		HcImage          *metal3api.Image
		SetCustomDeploy  bool
		SetPoweredOn     bool
		BmhImage         *metal3api.Image
		Updated          bool
		ExpectedBmhImage *metal3api.Image
	}

	DescribeTable("Test setBMHspec",
		func(tc testCaseSetBMHSpec) {
			hcBuilder := NewHostclaim(HostclaimName)
			if tc.SetImage {
				image := defaultImage
				if tc.HcImage != nil {
					image = *tc.HcImage
				}
				hcBuilder = hcBuilder.SetImage(image)
			}
			if tc.SetCustomDeploy {
				hcBuilder = hcBuilder.SetCustomDeploy("custom")
			}
			if tc.SetPoweredOn {
				hcBuilder = hcBuilder.SetPowerOn()
			}
			hostClaim := hcBuilder.Build()
			bmhBuilder := NewBaremetalhost("bmh", "ns", metal3api.StateAvailable)
			if tc.BmhImage != nil {
				bmhBuilder = bmhBuilder.SetImage(*tc.BmhImage)
			}
			bmh := bmhBuilder.Build()
			hostMgr, ok := NewManager(nil, GinkgoLogr, hostClaim, nil).(*Manager)
			Expect(ok).To(BeTrue())
			updated := hostMgr.setBmhSpec(bmh)
			if tc.ExpectedBmhImage != nil {
				Expect(bmh.Spec.Image).NotTo(BeNil())
				Expect(*bmh.Spec.Image).To(Equal(*tc.ExpectedBmhImage))
			} else if tc.SetImage && tc.BmhImage == nil {
				Expect(bmh.Spec.Image).NotTo(BeNil())
				Expect(*bmh.Spec.Image).To(Equal(defaultImage))
			}
			if tc.SetCustomDeploy {
				Expect(bmh.Spec.CustomDeploy).NotTo(BeNil())
				Expect(bmh.Spec.CustomDeploy.Method).To(Equal("custom"))
			}
			Expect(bmh.Spec.Online).To(Equal(tc.SetPoweredOn))
			Expect(updated).To(Equal(tc.Updated))
			updated = hostMgr.setBmhSpec(bmh)
			Expect(updated).To(BeFalse())
		},
		Entry("set image", testCaseSetBMHSpec{
			SetImage: true,
			Updated:  true,
		}),
		Entry("set custom deploy", testCaseSetBMHSpec{
			SetCustomDeploy: true,
			Updated:         true,
		}),
		Entry("set power on", testCaseSetBMHSpec{
			SetPoweredOn: true,
			Updated:      true,
		}),
		Entry("image change replaces the bmh image", testCaseSetBMHSpec{
			SetImage:         true,
			BmhImage:         &metal3api.Image{URL: "other"},
			ExpectedBmhImage: &defaultImage,
			Updated:          true,
		}),
		Entry("OCIAuthSecretName is stripped", testCaseSetBMHSpec{
			SetImage: true,
			HcImage: &metal3api.Image{
				URL:               defaultImage.URL,
				OCIAuthSecretName: new("hostclaim-local-secret"),
			},
			ExpectedBmhImage: &defaultImage,
			Updated:          true,
		}),
	)

	It("Test updateHostClaimStatus",
		func() {
			hostClaim := NewHostclaim(HostclaimName).SetAssociatedBMH("ns", "bmh").Build()
			bmh := NewBaremetalhost("bmh", "ns", metal3api.StateAvailable).
				SetCondition(metal3api.ProvisionedCondition, false, "reason1").
				SetCondition(metal3api.AvailableForProvisioningCondition, true, "reason2").
				SetCondition(metal3api.ReadyCondition, true, "reason3").
				Build()
			bmh.Status.PoweredOn = true
			fakeClient := fake.NewClientBuilder().WithScheme(setupScheme()).Build()
			hostMgr, ok := NewManager(fakeClient, GinkgoLogr, hostClaim, fakeClient).(*Manager)
			Expect(ok).To(BeTrue())
			hostMgr.updateHostClaimStatus(bmh)
			Expect(hostClaim.Status.PoweredOn).To(BeTrue())
			Expect(hostClaim.Status.HardwareData).NotTo(BeNil())
			Expect(hostClaim.Status.HardwareData.Name).To(Equal("bmh"))
			Expect(hostClaim.Status.HardwareData.Namespace).To(Equal("ns"))
			Expect(conditions.IsFalse(hostClaim, metal3api.ProvisionedCondition)).To(BeTrue())
			Expect(conditions.GetReason(hostClaim, metal3api.ProvisionedCondition)).To(Equal("reason1"))
			Expect(conditions.IsTrue(hostClaim, metal3api.AvailableForProvisioningCondition)).To(BeTrue())
			Expect(conditions.GetReason(hostClaim, metal3api.AvailableForProvisioningCondition)).To(Equal("reason2"))
			Expect(conditions.IsTrue(hostClaim, metal3api.HostReadyCondition)).To(BeTrue())
			Expect(conditions.GetReason(hostClaim, metal3api.HostReadyCondition)).To(Equal("reason3"))
		})

	type testCaseUpdate struct {
		HostClaim                *metal3api.HostClaim
		BareMetalHost            *metal3api.BareMetalHost
		ExpectFail               bool
		ExpectClear              bool
		ExpectAssociatedReason   string
		ExpectDisassociatedLabel bool
		ExpectSyncReason         string
		ExpectBmhImageURL        string
		ExpectBmhOnline          bool
		ExpectHostClaimPowerOn   bool
		ExpectHardwareData       bool
	}
	DescribeTable("test Update",
		func(tc testCaseUpdate) {
			ctx := context.TODO()
			hc := tc.HostClaim
			var bmh *metal3api.BareMetalHost
			if tc.BareMetalHost != nil {
				bmh = tc.BareMetalHost
			} else {
				bmh = NewBaremetalhost("bmh", "ns", metal3api.StateAvailable).SetConsumerRef(defaultConsumerRef).Build()
			}
			objects := []client.Object{
				hc, bmh,
				NewHostdeploypolicy("hdp", "ns").AcceptNames([]string{HostclaimNamespace}).Build(),
				NewNamespace("hcNs").Build(), NewNamespace("ns").Build(),
			}
			fakeClient := fake.NewClientBuilder().WithScheme(setupScheme()).WithObjects(objects...).Build()
			hostMgr := NewManager(fakeClient, GinkgoLogr, hc, fakeClient)
			err := hostMgr.Update(ctx)
			if tc.ExpectFail {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			if tc.ExpectSyncReason != "" {
				sync := conditions.Get(hc, metal3api.SynchronizedCondition)
				Expect(sync).NotTo(BeNil())
				Expect(sync.Reason).To(Equal(tc.ExpectSyncReason))
			}
			if tc.ExpectClear {
				Expect(hc.Status.BareMetalHost).To(BeNil())
				Expect(hc.Status.HardwareData).To(BeNil())
				Expect(hc.Status.PoweredOn).To(BeFalse())
				// associated should be reset
				assoc := conditions.Get(hc, metal3api.AssociatedCondition)
				Expect(assoc).NotTo(BeNil())
				Expect(assoc.Status).To(Equal(metav1.ConditionFalse))
				expectedReason := tc.ExpectAssociatedReason
				if expectedReason == "" {
					expectedReason = metal3api.MissingBareMetalHostReason
				}
				Expect(assoc.Reason).To(Equal(expectedReason))
				if tc.ExpectDisassociatedLabel {
					Expect(hc.Labels).To(HaveKey(metal3api.DisassociatedLabel))
				} else {
					Expect(hc.Labels).NotTo(HaveKey(metal3api.DisassociatedLabel))
				}
				for _, condType := range []string{metal3api.ProvisionedCondition, metal3api.AvailableForProvisioningCondition} {
					c := conditions.Get(hc, condType)
					Expect(c).NotTo(BeNil(), condType)
					Expect(c.Status).To(Equal(metav1.ConditionUnknown), condType)
				}
				return
			}
			bmhOut := &metal3api.BareMetalHost{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bmh), bmhOut)).To(Succeed())
			if tc.ExpectBmhImageURL != "" {
				Expect(bmhOut.Spec.Image).NotTo(BeNil())
				Expect(bmhOut.Spec.Image.URL).To(Equal(tc.ExpectBmhImageURL))
			}
			Expect(bmhOut.Spec.Online).To(Equal(tc.ExpectBmhOnline))
			Expect(hc.Status.PoweredOn).To(Equal(tc.ExpectHostClaimPowerOn))
			if tc.ExpectHardwareData {
				Expect(hc.Status.HardwareData).NotTo(BeNil())
				Expect(hc.Status.HardwareData.Name).To(Equal(bmh.Name))
				Expect(hc.Status.HardwareData.Namespace).To(Equal(bmh.Namespace))
				Expect(hc.Status.LastUpdated).NotTo(BeNil())
			}
			assoc := conditions.Get(hc, metal3api.AssociatedCondition)
			Expect(assoc).NotTo(BeNil())
			Expect(assoc.Status).To(Equal(metav1.ConditionTrue))
		},
		Entry("Regular case (no spec change)", testCaseUpdate{
			HostClaim:          NewHostclaim(HostclaimName).SetAssociatedBMH("ns", "bmh").Build(),
			ExpectSyncReason:   metal3api.ConfigurationSyncedReason,
			ExpectHardwareData: true,
		}),
		Entry("Propagates image and power on to BMH", testCaseUpdate{
			HostClaim: NewHostclaim(HostclaimName).SetImage(defaultImage).SetPowerOn().
				SetAssociatedBMH("ns", "bmh").Build(),
			ExpectSyncReason:   metal3api.ConfigurationSyncedReason,
			ExpectBmhImageURL:  defaultImage.URL,
			ExpectBmhOnline:    true,
			ExpectHardwareData: true,
		}),
		Entry("Image change on an already-provisioned BMH is propagated directly", testCaseUpdate{
			HostClaim: NewHostclaim(HostclaimName).SetImage(metal3api.Image{URL: "new"}).
				SetAssociatedBMH("ns", "bmh").Build(),
			BareMetalHost: NewBaremetalhost("bmh", "ns", metal3api.StateProvisioned).
				SetConsumerRef(defaultConsumerRef).
				SetImage(metal3api.Image{URL: "old"}).Build(),
			ExpectSyncReason:   metal3api.ConfigurationSyncedReason,
			ExpectBmhImageURL:  "new",
			ExpectHardwareData: true,
		}),
		Entry("Mirrors BMH power state into hostClaim status", testCaseUpdate{
			HostClaim: NewHostclaim(HostclaimName).SetPowerOn().
				SetAssociatedBMH("ns", "bmh").Build(),
			BareMetalHost: func() *metal3api.BareMetalHost {
				b := NewBaremetalhost("bmh", "ns", metal3api.StateAvailable).
					SetConsumerRef(defaultConsumerRef).SetPowerOn().Build()
				b.Status.PoweredOn = true
				return b
			}(),
			ExpectSyncReason:       metal3api.ConfigurationSyncedReason,
			ExpectBmhOnline:        true,
			ExpectHostClaimPowerOn: true,
			ExpectHardwareData:     true,
		}),
		Entry("badly associated case", testCaseUpdate{
			HostClaim:                NewHostclaim("other").SetAssociatedBMH("ns", "bmh").Build(),
			ExpectSyncReason:         metal3api.BareMetalHostNotSynchronizedReason,
			ExpectClear:              true,
			ExpectAssociatedReason:   metal3api.UnexpectedDisassociationReason,
			ExpectDisassociatedLabel: true,
		}),
		Entry("no bmh", testCaseUpdate{
			HostClaim:                NewHostclaim(HostclaimName).SetAssociatedBMH("ns", "other").Build(),
			ExpectSyncReason:         metal3api.BareMetalHostNotSynchronizedReason,
			ExpectClear:              true,
			ExpectAssociatedReason:   metal3api.UnexpectedDisassociationReason,
			ExpectDisassociatedLabel: true,
		}),
		Entry("no status reference", testCaseUpdate{
			HostClaim:        NewHostclaim(HostclaimName).Build(),
			ExpectSyncReason: metal3api.BareMetalHostNotSynchronizedReason,
			ExpectClear:      true,
		}),
		Entry("no bmh, but auto-recover policy opts out of fencing", testCaseUpdate{
			HostClaim: NewHostclaim(HostclaimName).
				SetDisassociationPolicy(metal3api.DisassociationPolicyAutoRecover).
				SetAssociatedBMH("ns", "other").Build(),
			ExpectSyncReason: metal3api.BareMetalHostNotSynchronizedReason,
			ExpectClear:      true,
		}),
	)

	// unit tests on getAssociatedBMH taking into account that the cached BMH may be out
	// of sync with the real BMH from the APIReader. Two fake clients are used to simulate the
	// difference.
	var otherConsumerRef = corev1.ObjectReference{
		Name:       "other",
		Namespace:  HostclaimNamespace,
		Kind:       HostClaimKind,
		APIVersion: metal3api.GroupVersion.String(),
	}
	type testCaseGetAssociatedBMH struct {
		CachedConsumerRef *corev1.ObjectReference
		RealConsumerRef   *corev1.ObjectReference
		RealBMHMissing    bool
		ExpectConsumerRef bool
		ExpectError       error
	}
	DescribeTable("test getAssociatedBMH cache staleness",
		func(tc testCaseGetAssociatedBMH) {
			ctx := context.TODO()
			hc := NewHostclaim(HostclaimName).SetAssociatedBMH("ns", "bmh").Build()

			cachedBmhBuilder := NewBaremetalhost("bmh", "ns", metal3api.StateAvailable)
			if tc.CachedConsumerRef != nil {
				cachedBmhBuilder = cachedBmhBuilder.SetConsumerRef(*tc.CachedConsumerRef)
			}
			cachedBmh := cachedBmhBuilder.Build()
			cacheClient := fake.NewClientBuilder().WithScheme(setupScheme()).WithObjects(hc, cachedBmh).Build()

			apiObjects := []client.Object{}
			if !tc.RealBMHMissing {
				realBmhBuilder := NewBaremetalhost("bmh", "ns", metal3api.StateAvailable)
				if tc.RealConsumerRef != nil {
					realBmhBuilder = realBmhBuilder.SetConsumerRef(*tc.RealConsumerRef)
				}
				realBmh := realBmhBuilder.Build()
				apiObjects = append(apiObjects, realBmh)
			}
			apiClient := fake.NewClientBuilder().WithScheme(setupScheme()).WithObjects(apiObjects...).Build()

			hostMgr, ok := NewManager(cacheClient, GinkgoLogr, hc, apiClient).(*Manager)
			Expect(ok).To(BeTrue())

			bmh, err := hostMgr.getAssociatedBMH(ctx)
			if tc.ExpectError != nil {
				Expect(errors.Is(err, tc.ExpectError)).To(BeTrue())
				Expect(bmh).To(BeNil())
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(bmh).NotTo(BeNil())
			if tc.ExpectConsumerRef {
				Expect(bmh.Spec.ConsumerRef).NotTo(BeNil())
			}
		},
		Entry("standard successful call (cache updated)", testCaseGetAssociatedBMH{
			CachedConsumerRef: &defaultConsumerRef,
			RealBMHMissing:    true,
			ExpectConsumerRef: true,
		}),
		Entry("successful call through APIReader", testCaseGetAssociatedBMH{
			CachedConsumerRef: nil,
			RealConsumerRef:   &defaultConsumerRef,
			ExpectConsumerRef: true,
		}),
		Entry("No association even through APIReader on consumerRef", testCaseGetAssociatedBMH{
			CachedConsumerRef: nil,
			RealConsumerRef:   nil,
			ExpectError:       ErrNoBMH,
		}),
		Entry("BMH has disappeared on APIReader call", testCaseGetAssociatedBMH{
			CachedConsumerRef: nil,
			RealBMHMissing:    true,
			ExpectError:       ErrNoBMH,
		}),
		Entry("real conflict in cache (no check on APIReader)", testCaseGetAssociatedBMH{
			CachedConsumerRef: &otherConsumerRef,
			RealConsumerRef:   &defaultConsumerRef,
			ExpectError:       ErrNoBMH,
		}),
	)

	type testCaseDelete struct {
		HostClaim           *metal3api.HostClaim
		BareMetalHost       *metal3api.BareMetalHost
		ExpectRequeue       bool
		ExpectBmhGone       bool
		ExpectImageCleared  bool
		ExpectCustomCleared bool
	}
	DescribeTable("Test Delete",
		func(tc testCaseDelete) {
			ctx := context.TODO()
			hc := tc.HostClaim
			if hc == nil {
				hc = NewHostclaim(HostclaimName).
					SetUserData("sec1").SetMetaData("sec2").SetNetworkData("sec3").
					SetAssociatedBMH("ns", "bmh").Build()
			}
			objects := []client.Object{
				hc,
				NewHostdeploypolicy("hdp", "ns").AcceptNames([]string{HostclaimNamespace}).Build(),
				NewNamespace("hcNs").Build(), NewNamespace("ns").Build(),
			}
			if tc.BareMetalHost != nil {
				objects = append(objects, tc.BareMetalHost)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(setupScheme()).WithObjects(objects...).Build()
			hostMgr := NewManager(fakeClient, GinkgoLogr, hc, fakeClient)
			err := hostMgr.Delete(ctx)
			if tc.ExpectBmhGone || tc.BareMetalHost == nil {
				Expect(err).NotTo(HaveOccurred(), "Delete returns nil when there is no reachable BMH")
				return
			}
			bmhOut := &metal3api.BareMetalHost{}
			getErr := fakeClient.Get(ctx, types.NamespacedName{Namespace: "ns", Name: "bmh"}, bmhOut)
			Expect(getErr).NotTo(HaveOccurred())
			if tc.ExpectRequeue {
				Expect(err).To(HaveOccurred())
				isRequeue, _ := IsRequeueAfterError(err)
				Expect(isRequeue).To(BeTrue())
				Expect(bmhOut.Spec.ConsumerRef).NotTo(BeNil(), "Access to bmh is kept while waiting")
			} else {
				Expect(err).NotTo(HaveOccurred())
				Expect(bmhOut.Spec.ConsumerRef).To(BeNil(), "Access to bmh is revoked")
			}
			if tc.ExpectImageCleared {
				Expect(bmhOut.Spec.Image).To(BeNil(), "Image was cleared")
			}
			if tc.ExpectCustomCleared {
				Expect(bmhOut.Spec.CustomDeploy).To(BeNil(), "CustomDeploy was cleared")
			}
			Expect(bmhOut.Spec.Online).To(BeFalse(), "host is offline")
		},
		Entry("Wait for deprovisioning: image is cleared, requeue", testCaseDelete{
			BareMetalHost: NewBaremetalhost("bmh", "ns", metal3api.StateProvisioned).
				SetConsumerRef(defaultConsumerRef).SetImage(defaultImage).SetPowerOn().Build(),
			ExpectRequeue:      true,
			ExpectImageCleared: true,
		}),
		Entry("Wait for deprovisioning with customDeploy", testCaseDelete{
			BareMetalHost: NewBaremetalhost("bmh", "ns", metal3api.StateProvisioned).
				SetConsumerRef(defaultConsumerRef).SetCustomDeploy("custom").SetPowerOn().Build(),
			ExpectRequeue:       true,
			ExpectCustomCleared: true,
		}),
		Entry("Wait for provisioning state to transition after online was cleared", testCaseDelete{
			BareMetalHost: NewBaremetalhost("bmh", "ns", metal3api.StateDeprovisioning).
				SetConsumerRef(defaultConsumerRef).Build(),
			ExpectRequeue: true,
		}),
		Entry("ExternallyProvisioned: wait until host actually powers off", testCaseDelete{
			BareMetalHost: func() *metal3api.BareMetalHost {
				b := NewBaremetalhost("bmh", "ns", metal3api.StateExternallyProvisioned).
					SetConsumerRef(defaultConsumerRef).Build()
				b.Status.PoweredOn = true
				return b
			}(),
			ExpectRequeue: true,
		}),
		Entry("ExternallyProvisioned, already powered off: cleanup", testCaseDelete{
			BareMetalHost: NewBaremetalhost("bmh", "ns", metal3api.StateExternallyProvisioned).
				SetConsumerRef(defaultConsumerRef).Build(),
		}),
		Entry("Last step, cleanup", testCaseDelete{
			BareMetalHost: NewBaremetalhost("bmh", "ns", metal3api.StateAvailable).
				SetConsumerRef(defaultConsumerRef).Build(),
		}),
		Entry("No BMH", testCaseDelete{
			BareMetalHost: nil,
			ExpectBmhGone: true,
		}),
		Entry("HostClaim status has no BMH reference", testCaseDelete{
			HostClaim: NewHostclaim(HostclaimName).Build(),
			BareMetalHost: NewBaremetalhost("bmh", "ns", metal3api.StateAvailable).
				SetConsumerRef(defaultConsumerRef).Build(),
			ExpectBmhGone: true,
		}),
		Entry("BMH ConsumerRef points elsewhere: nothing to clean", testCaseDelete{
			BareMetalHost: NewBaremetalhost("bmh", "ns", metal3api.StateAvailable).
				SetConsumerRef(corev1.ObjectReference{
					Name:       "other",
					Namespace:  HostclaimNamespace,
					Kind:       HostClaimKind,
					APIVersion: metal3api.GroupVersion.String(),
				}).Build(),
			ExpectBmhGone: true,
		}),
	)
})

func TestManagers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Manager Suite")
}
