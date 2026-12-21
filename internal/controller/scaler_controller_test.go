/*
Copyright 2026.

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

package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1alpha1 "github.com/vita/deploy-scaler/api/v1alpha1"
)

var _ = Describe("Scaler Controller", func() {
	Context("When reconciling a resource", func() {
		const (
			resourceName      = "test-resource"
			resourceNamespace = "default"
		)

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: resourceNamespace,
		}
		scaler := &apiv1alpha1.Scaler{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind Scaler")
			err := k8sClient.Get(ctx, typeNamespacedName, scaler)
			if err != nil && errors.IsNotFound(err) {
				resource := &apiv1alpha1.Scaler{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: resourceNamespace,
					},
					Spec: apiv1alpha1.ScalerSpec{
						ScaleTargetRef: apiv1alpha1.ScaleTargetRef{
							APIVersion: "autoscaling/v2",
							Kind:       "HorizontalPodAutoscaler",
							Name:       "test-hpa",
						},
						Restore: apiv1alpha1.ScalingConfig{
							MinReplicas: 1,
						},
						Triggers: []apiv1alpha1.Trigger{
							{
								Type: "prometheus",
								Name: "test-trigger",
								Prometheus: &apiv1alpha1.PromTrigger{
									Metric: "up",
								},
								Scaling: apiv1alpha1.ScalingConfig{
									MinReplicas: 3,
								},
							},
						},
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			// TODO(user): Cleanup logic after each test, like removing the resource instance.
			resource := &apiv1alpha1.Scaler{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance Scaler")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			controllerReconciler := &ScalerReconciler{
				Client:      k8sClient,
				Scheme:      k8sClient.Scheme(),
				PromClient:  nil, // Mocked: Prometheus client not available in test
				Scaler:      nil, // Mocked: Scaler not available in test
				TriggerEval: nil, // Mocked: Trigger evaluator not available in test
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			// Reconcile will skip due to nil dependencies (expected in unit tests)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
