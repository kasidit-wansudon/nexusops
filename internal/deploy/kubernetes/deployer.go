// Package kubernetes runs services as Deployments of a Kubernetes cluster.
package kubernetes

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/kasidit-wansudon/nexusops/internal/deploy/strategy"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/docker"
	"github.com/kasidit-wansudon/nexusops/internal/pkg/k8s"
)

// Deployer manages Kubernetes workloads in one namespace.
type Deployer struct {
	client    *k8s.K8sClient
	namespace string
	poll      time.Duration
}

// NewDeployer returns a Deployer for the given namespace.
func NewDeployer(client *k8s.K8sClient, namespace string) *Deployer {
	if namespace == "" {
		namespace = "default"
	}
	return &Deployer{client: client, namespace: namespace, poll: 2 * time.Second}
}

// Resources are the limits of one pod in the notation of Kubernetes.
type Resources struct {
	CPU    string
	Memory string
}

// Deploy creates or updates the Deployment and the Service called target.Name
// and, when host is not empty, an Ingress for that host. It returns once all
// replicas run the new version. Kubernetes keeps the old pods until new ones are
// ready, so a version that never becomes ready gets no traffic; the caller then
// has to deploy the previous version again.
func (d *Deployer) Deploy(ctx context.Context, target *strategy.DeployTarget, limits Resources, host string) error {
	port := int32(target.Port)
	hc := target.HealthCheck
	var pull corev1.PullPolicy
	if strings.HasPrefix(target.Image, docker.LocalImages) {
		pull = corev1.PullNever // see docker.EnsureImage
	}
	err := d.client.ApplyDeployment(ctx, d.namespace, &k8s.DeploymentConfig{
		Name:          target.Name,
		Image:         target.Image,
		Replicas:      int32(target.Replicas),
		Ports:         []int32{port},
		Env:           target.Env,
		Labels:        target.Labels,
		Resources:     k8s.ResourceConfig{CPULimit: limits.CPU, MemoryLimit: limits.Memory},
		HealthPath:    hc.Path,
		HealthPeriod:  hc.Interval,
		HealthTimeout: hc.Timeout,
		HealthRetries: int32(hc.Retries),
		PullPolicy:    pull,
	})
	if err != nil {
		return err
	}
	err = d.client.ApplyService(ctx, d.namespace, &k8s.ServiceConfig{
		Name:     target.Name,
		Ports:    []k8s.ServicePort{{Name: "http", Port: port, TargetPort: port}},
		Selector: map[string]string{"app.kubernetes.io/name": target.Name},
	})
	if err != nil {
		return err
	}
	if host != "" {
		if err := d.client.ApplyIngress(ctx, d.namespace, target.Name, host, port); err != nil {
			return err
		}
	}
	limit := time.Minute + hc.Interval*time.Duration(hc.Retries)*time.Duration(max(1, target.Replicas))
	return d.waitForRollout(ctx, target.Name, limit)
}

func (d *Deployer) waitForRollout(ctx context.Context, name string, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		status, err := d.client.GetDeploymentStatus(ctx, d.namespace, name)
		if err != nil {
			return err
		}
		if status.Observed && status.UpdatedReplicas == status.Replicas &&
			status.AvailableReplicas == status.Replicas && status.TotalPods == status.Replicas {
			return nil
		}
		for _, c := range status.Conditions {
			if status.Observed && c.Type == "Progressing" && c.Status == "False" {
				return fmt.Errorf("rollout of %s failed: %s", name, c.Message)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("rollout of %s: %d of %d replicas are ready after %s", name, status.UpdatedReplicas, status.Replicas, limit)
		case <-time.After(d.poll):
		}
	}
}

// Delete removes everything that Deploy created.
func (d *Deployer) Delete(ctx context.Context, name string) error {
	if err := d.client.DeleteIngress(ctx, d.namespace, name); err != nil {
		return err
	}
	if err := d.client.DeleteService(ctx, d.namespace, name); err != nil {
		return err
	}
	return d.client.DeleteDeployment(ctx, d.namespace, name)
}

// Scale changes the number of replicas.
func (d *Deployer) Scale(ctx context.Context, name string, replicas int) error {
	return d.client.ScaleDeployment(ctx, d.namespace, name, int32(replicas))
}

// Ready returns how many replicas are ready and how many are wanted.
func (d *Deployer) Ready(ctx context.Context, name string) (ready, wanted int, err error) {
	status, err := d.client.GetDeploymentStatus(ctx, d.namespace, name)
	if err != nil {
		return 0, 0, err
	}
	return int(status.ReadyReplicas), int(status.Replicas), nil
}

// Pods returns the names of the pods.
func (d *Deployer) Pods(ctx context.Context, name string) ([]string, error) {
	return d.client.PodNames(ctx, d.namespace, name)
}

// FollowLogs copies the log of a pod until it ends or ctx is done. Every line
// starts with its time.
func (d *Deployer) FollowLogs(ctx context.Context, pod string, since time.Time, out io.Writer) error {
	stream, err := d.client.FollowPodLogs(ctx, d.namespace, pod, since)
	if err != nil {
		return err
	}
	defer stream.Close()
	if _, err := io.Copy(out, stream); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// Address is the address of the service inside the cluster.
func (d *Deployer) Address(name string, port int) string {
	return fmt.Sprintf("%s.%s.svc:%d", name, d.namespace, port)
}
