package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"math"
	"net/http"
	"os"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

var errNoReadyEndpoints = errors.New("no ready endpoints")

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: readiness-checker <command> [flags]")
		fmt.Println("Commands:")
		fmt.Println("  check-endpoints    Check if reports server endpoints are ready")
		fmt.Println("  check-http      	  Check HTTP endpoint availability")
		fmt.Println("  scale-deploy       Scale a group of deployments to a desired target number")
		fmt.Println("  delete-webhooks    Delete wehooks managed by kyverno")
		os.Exit(1)
	}

	command := os.Args[1]

	switch command {
	case "check-endpoints":
		runCheckEndpoints()
	case "check-http":
		runCheckHTTP()
	case "scale-deploy":
		runScaleDeploy()
	case "delete-webhooks":
		runDeleteWebhooks()
	default:
		fmt.Printf("Unknown command: %s\n", command)
		fmt.Println("Available commands: check-endpoints, check-metrics, scale-deploy, delete-webhooks")
		os.Exit(1)
	}
}

func runDeleteWebhooks() {
	var label string

	fs := flag.NewFlagSet("delete-webhooks", flag.ExitOnError)
	fs.StringVar(&label, "label", "webhook.kyverno.io/managed-by=kyverno", "Label to use for selecting webhooks to delete")

	err := fs.Parse(os.Args[2:])
	if err != nil {
		fmt.Printf("error parsing flags: %s", err.Error())
		os.Exit(1)
	}

	clientset, err := getKubernetesClient()
	if err != nil {
		fmt.Printf("Failed to create Kubernetes client: %v\n", err)
		os.Exit(1)
	}

	if err := deleteWebhooks(context.Background(), clientset, label); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func deleteWebhooks(ctx context.Context, clientset kubernetes.Interface, label string) error {
	var errs []error

	mwCfgs, err := clientset.AdmissionregistrationV1().MutatingWebhookConfigurations().List(ctx, metav1.ListOptions{LabelSelector: label})
	if err != nil {
		return fmt.Errorf("failed to fetch mutating webhook configurations: %w", err)
	}
	for _, mw := range mwCfgs.Items {
		if err := clientset.AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(ctx, mw.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("failed to delete mutating webhook configuration %q: %w", mw.Name, err))
		}
	}

	vwCfgs, err := clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations().List(ctx, metav1.ListOptions{LabelSelector: label})
	if err != nil {
		return fmt.Errorf("failed to fetch validating webhook configurations: %w", err)
	}
	for _, vw := range vwCfgs.Items {
		if err := clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations().Delete(ctx, vw.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("failed to delete validating webhook configuration %q: %w", vw.Name, err))
		}
	}
	return errors.Join(errs...)
}

func runScaleDeploy() {
	var (
		label     string
		namespace string
		replicas  int
	)

	fs := flag.NewFlagSet("scale-deploy", flag.ExitOnError)
	fs.StringVar(&namespace, "namespace", "kyverno", "Kubernetes namespace")
	fs.IntVar(&replicas, "replicas", 0, "The desired count of replicas for the group of deployments")
	fs.StringVar(&label, "label", "app.kubernetes.io/part-of=kyverno", "Label to use for selecting deployments to scale down")
	err := fs.Parse(os.Args[2:])
	if err != nil {
		fmt.Printf("error parsing flags: %s", err.Error())
		os.Exit(1)
	}

	if err := validateReplicas(replicas); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	clientset, err := getKubernetesClient()
	if err != nil {
		fmt.Printf("Failed to create Kubernetes client: %v\n", err)
		os.Exit(1)
	}

	if err := scaleDeploy(context.Background(), clientset, namespace, label, replicas); err != nil {
		fmt.Println(err)
	}
}

func validateReplicas(replicas int) error {
	if replicas < 0 || replicas > math.MaxInt32 {
		return fmt.Errorf("passed replica count is not in the allowed range, must be between zero and %d. got: %d", math.MaxInt32, replicas)
	}
	return nil
}

func scaleDeploy(ctx context.Context, clientset kubernetes.Interface, namespace, label string, replicas int) error {
	if err := validateReplicas(replicas); err != nil {
		return err
	}

	depls, err := clientset.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: label})
	if err != nil {
		return fmt.Errorf("failed to fetch deployments with the specified label (%v): %w", label, err)
	}

	var errs []error
	// #nosec G115
	replicaI32 := int32(replicas)
	for _, d := range depls.Items {
		scale := &autoscalingv1.Scale{
			ObjectMeta: metav1.ObjectMeta{
				Name:      d.Name,
				Namespace: namespace,
			},
			Spec: autoscalingv1.ScaleSpec{
				Replicas: replicaI32,
			},
		}
		if _, err := clientset.AppsV1().Deployments(namespace).UpdateScale(ctx, d.Name, scale, metav1.UpdateOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("failed to scale deployment %v to %d: %w", d.Name, replicas, err))
		}
	}
	return errors.Join(errs...)
}

func runCheckEndpoints() {
	var (
		serviceName string
		namespace   string
		timeout     time.Duration
	)

	fs := flag.NewFlagSet("check-endpoints", flag.ExitOnError)
	fs.StringVar(&serviceName, "service-name", "", "Service name")
	fs.StringVar(&namespace, "namespace", "", "Kubernetes namespace")
	fs.DurationVar(&timeout, "timeout", 300*time.Second, "Timeout duration")
	err := fs.Parse(os.Args[2:])
	if err != nil {
		fmt.Printf("error parsing flags: %s", err.Error())
		os.Exit(1)
	}

	if namespace == "" {
		fmt.Println("Error: --namespace is required")
		os.Exit(1)
	}
	if serviceName == "" {
		fmt.Println("Error: --service-name is required")
		os.Exit(1)
	}

	clientset, err := getKubernetesClient()
	if err != nil {
		fmt.Printf("Failed to create Kubernetes client: %v\n", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := checkEndpoints(ctx, clientset, serviceName, namespace, 5*time.Second); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			fmt.Printf("Timeout reached after %s. service %s is not ready.\n", timeout, serviceName)
			os.Exit(1)
		}
		panic(err)
	}
	fmt.Println("endpoint is ready!")
}

func checkEndpoints(ctx context.Context, clientset kubernetes.Interface, serviceName, namespace string, retryInterval time.Duration) error {
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < 2*retryInterval {
			retryInterval = remaining / 2
		}
	}
	var existingEndpointSliceNames []string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := attemptCheckEndpoints(ctx, clientset, serviceName, namespace, existingEndpointSliceNames)
		if err == nil {
			return nil
		}
		if err != errNoReadyEndpoints {
			return err
		}
		fmt.Printf("failed to find a ready endpoint, retrying in %s\n", retryInterval)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

func runCheckHTTP() {
	var (
		serviceName string
		namespace   string
		path        string
		https       bool
		port        int
		timeout     time.Duration
	)

	fs := flag.NewFlagSet("check-http", flag.ExitOnError)
	fs.StringVar(&serviceName, "service-name", "", "Service name")
	fs.StringVar(&namespace, "namespace", "", "Kubernetes namespace")
	fs.StringVar(&path, "path", "", "The endpoint path")
	fs.BoolVar(&https, "https", false, "Use HTTPS in the request")
	fs.IntVar(&port, "port", 8000, "Service port")
	fs.DurationVar(&timeout, "timeout", 60*time.Second, "HTTP request timeout")
	err := fs.Parse(os.Args[2:])
	if err != nil {
		fmt.Printf("error parsing flags: %s", err.Error())
		os.Exit(1)
	}

	if serviceName == "" {
		fmt.Println("Error: --service-name is required")
		os.Exit(1)
	}
	if namespace == "" {
		fmt.Println("Error: --namespace is required")
		os.Exit(1)
	}

	url := fmt.Sprintf("http://%s.%s:%d/%s", serviceName, namespace, port, path)
	if https {
		url = fmt.Sprintf("https://%s.%s:%d/%s", serviceName, namespace, port, path)
	}

	fmt.Printf("Checking endpoint: %s\n", url)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec
			},
		},
	}

	if err := checkHTTP(ctx, client, url, 5*time.Second); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func checkHTTP(ctx context.Context, client *http.Client, url string, retryInterval time.Duration) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("error building request: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for endpoint %s to become ready: %w", url, ctx.Err())
		default:
			resp, err := client.Do(req)
			if err != nil {
				fmt.Printf("Failed to fetch: %s\n", err.Error())
			} else {
				fmt.Printf("HTTP Status: %s\n", resp.Status)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
				fmt.Printf("Endpoint returned non-OK status: %d\n", resp.StatusCode)
			}

			select {
			case <-ctx.Done():
				return fmt.Errorf("timeout waiting for endpoint %s to become ready: %w", url, ctx.Err())
			case <-time.After(retryInterval):
			}
		}
	}
}

func attemptCheckEndpoints(ctx context.Context, clientset kubernetes.Interface, svcName, namespace string, existingEndpointSliceNames []string) error {
	if existingEndpointSliceNames == nil {
		endpointSlices, err := clientset.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for _, e := range endpointSlices.Items {
			for _, owner := range e.OwnerReferences {
				if owner.Kind == "Service" && owner.Name == svcName {
					// we are ready, no need to do further processing
					for _, endpoint := range e.Endpoints {
						if endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready {
							return nil
						}
					}

					// we aren't ready, need to store the endpoints to later fetch them with Get
					if existingEndpointSliceNames == nil {
						existingEndpointSliceNames = []string{}
					}
					for _, existing := range existingEndpointSliceNames {
						if e.Name == existing {
							continue
						}
					}
					existingEndpointSliceNames = append(existingEndpointSliceNames, e.Name)
				}
			}
		}
		return errNoReadyEndpoints
	}
	// we had existing endpoints from the previous list call. get those again and check if they became ready
	for _, existingEps := range existingEndpointSliceNames {
		eps, err := clientset.DiscoveryV1().EndpointSlices(namespace).Get(ctx, existingEps, metav1.GetOptions{})
		if err != nil {
			fmt.Printf("Error fetching endpoint %s: %s", eps, err.Error())
			continue
		}
		for _, endpoint := range eps.Endpoints {
			if endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready {
				return nil
			}
		}
	}

	return errNoReadyEndpoints
}

func getKubernetesClient() (*kubernetes.Clientset, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize kube client: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create clientset: %w", err)
	}

	return clientset, nil
}
