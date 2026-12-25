package kubernetes

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/k8s"
)

var ctx = context.Background()

// cluster is a clientset without controllers; settle plays their part and
// reports ready pods.
func cluster(t *testing.T, ready bool) (*fake.Clientset, *Deployer) {
	clientset := fake.NewSimpleClientset()
	d := NewDeployer(k8s.NewFromClientset(clientset), "apps")
	d.poll = 10 * time.Millisecond
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		api := clientset.AppsV1().Deployments("apps")
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			list, _ := api.List(ctx, metav1.ListOptions{})
			for _, dep := range list.Items {
				n := *dep.Spec.Replicas
				if ready {
					dep.Status = appsv1.DeploymentStatus{Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n}
				} else {
					dep.Status = appsv1.DeploymentStatus{Replicas: n, Conditions: []appsv1.DeploymentCondition{
						{Type: appsv1.DeploymentProgressing, Status: "False", Message: "progress deadline exceeded"},
					}}
				}
				_, _ = api.UpdateStatus(ctx, &dep, metav1.UpdateOptions{})
			}
		}
	}()
	return clientset, d
}

func service(image string) *strategy.DeployTarget {
	return &strategy.DeployTarget{
		Name: "shop", Image: image, Replicas: 2, Port: 8080, Env: map[string]string{"A": "1"},
		HealthCheck: strategy.HealthCheck{Path: "/health", Interval: 5 * time.Second, Timeout: 2 * time.Second, Retries: 3},
	}
}

func TestDeployCreatesAndUpdates(t *testing.T) {
	clientset, d := cluster(t, true)
	require.NoError(t, d.Deploy(ctx, service("shop:1"), Resources{CPU: "500m", Memory: "256Mi"}, "shop.example.com"))

	dep, err := clientset.AppsV1().Deployments("apps").Get(ctx, "shop", metav1.GetOptions{})
	require.NoError(t, err)
	c := dep.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "shop:1", c.Image)
	assert.Equal(t, "/health", c.ReadinessProbe.HTTPGet.Path)
	assert.Equal(t, int32(5), c.ReadinessProbe.PeriodSeconds)
	assert.Equal(t, "256Mi", c.Resources.Limits.Memory().String())
	assert.Equal(t, int32(0), dep.Spec.Strategy.RollingUpdate.MaxUnavailable.IntVal)

	svc, err := clientset.CoreV1().Services("apps").Get(ctx, "shop", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, dep.Spec.Selector.MatchLabels, svc.Spec.Selector)
	ing, err := clientset.NetworkingV1().Ingresses("apps").Get(ctx, "shop", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "shop.example.com", ing.Spec.Rules[0].Host)

	require.NoError(t, d.Deploy(ctx, service("shop:2"), Resources{}, "shop.example.com"))
	dep, _ = clientset.AppsV1().Deployments("apps").Get(ctx, "shop", metav1.GetOptions{})
	assert.Equal(t, "shop:2", dep.Spec.Template.Spec.Containers[0].Image)
	assert.Empty(t, dep.Spec.Template.Spec.Containers[0].ImagePullPolicy)

	require.NoError(t, d.Deploy(ctx, service("nexusops/shop:3"), Resources{}, "shop.example.com"))
	dep, _ = clientset.AppsV1().Deployments("apps").Get(ctx, "shop", metav1.GetOptions{})
	assert.Equal(t, corev1.PullNever, dep.Spec.Template.Spec.Containers[0].ImagePullPolicy, "built here, not in a registry")

	require.NoError(t, d.Scale(ctx, "shop", 4))
	dep, _ = clientset.AppsV1().Deployments("apps").Get(ctx, "shop", metav1.GetOptions{})
	assert.Equal(t, int32(4), *dep.Spec.Replicas)

	require.NoError(t, d.Delete(ctx, "shop"))
	require.NoError(t, d.Delete(ctx, "shop"), "deleting twice is fine")
	_, _, err = d.Ready(ctx, "shop")
	assert.Error(t, err)
}

func TestFailedRolloutIsReported(t *testing.T) {
	_, d := cluster(t, false)
	assert.ErrorContains(t, d.Deploy(ctx, service("shop:1"), Resources{}, ""), "progress deadline exceeded")
}

func TestForeignDeploymentIsNotTouched(t *testing.T) {
	clientset, d := cluster(t, true)
	replicas := int32(1)
	_, err := clientset.AppsV1().Deployments("apps").Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "shop"}, Spec: appsv1.DeploymentSpec{Replicas: &replicas},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	assert.ErrorContains(t, d.Deploy(ctx, service("shop:1"), Resources{}, ""), "not managed by NexusOps")
}

func TestInvalidLimit(t *testing.T) {
	_, d := cluster(t, true)
	assert.ErrorContains(t, d.Deploy(ctx, service("shop:1"), Resources{Memory: "lots"}, ""), "lots")
}
