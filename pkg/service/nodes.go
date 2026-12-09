package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	drain "k8s.io/kubectl/pkg/drain"

	"github.com/keikoproj/lifecycle-manager/pkg/log"
	"k8s.io/client-go/kubernetes"
)

func getNodeByInstance(k kubernetes.Interface, instanceID string) (v1.Node, bool) {
	var foundNode v1.Node
	nodes, err := k.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		log.Errorf("failed to list nodes: %v", err)
		return foundNode, false
	}

	for _, node := range nodes.Items {
		providerID := node.Spec.ProviderID
		splitProviderID := strings.Split(providerID, "/")
		foundID := splitProviderID[len(splitProviderID)-1]

		if instanceID == foundID {
			return node, true
		}
	}

	return foundNode, false
}

func getNodeByName(k kubernetes.Interface, nodeName string) (v1.Node, bool) {
	var foundNode v1.Node
	nodes, err := k.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		log.Errorf("failed to list nodes: %v", err)
		return foundNode, false
	}

	for _, node := range nodes.Items {
		if node.Name == nodeName {
			return node, true
		}
	}

	return foundNode, false
}

func isNodeStatusInCondition(node v1.Node, condition v1.ConditionStatus) bool {
	var (
		conditions = node.Status.Conditions
	)
	for _, c := range conditions {
		if c.Type == v1.NodeReady {
			if c.Status == condition {
				return true
			}
		}
	}
	return false
}

func drainNode(kubeClient kubernetes.Interface, node *v1.Node, timeout, retryInterval int64, retryAttempts uint) error {
	var err error = nil
	if timeout == 0 {
		log.Warn("skipping drain since timeout was set to 0")
		return nil
	}

	for retryAttempts > 0 {
		// create a copy of the node obj, since RunCordonOrUncordon() modifies the node obj
		nodeCopy := node.DeepCopy()
		err = drainNodeUtil(nodeCopy, int(timeout), kubeClient)
		if err == nil {
			log.Infof("drain succeeded, node %v", node.Name)
			return nil
		}
		log.Errorf("failed to drain node %v, error: %v", node.Name, err)
		retryAttempts -= 1
		if retryAttempts > 0 {
			log.Infof("retrying drain, node %v", node.Name)
		}
	}

	return err
}

func deleteNode(kubeClient kubernetes.Interface, node *v1.Node) error {
	err := deleteNodeUtil(node, kubeClient)
	if err != nil {
		log.Errorf("failed to delete node %v  error: %v ", node.Name, err)
		return err
	}

	log.Info("node successfully deleted")
	return nil
}

func runCommand(call string, arg []string) (string, error) {
	log.Debugf("invoking >> %s %s", call, arg)
	out, err := exec.Command(call, arg...).CombinedOutput()
	if err != nil {
		log.Errorf("call failed with output: %s,  error: %s", string(out), err)
		return string(out), err
	}
	log.Debugf("call succeeded with output: %s", string(out))
	return string(out), err
}

func labelNode(kubectlPath, nodeName, labelKey, labelValue string) error {
	label := fmt.Sprintf("%v=%v", labelKey, labelValue)
	labelArgs := []string{"label", "--overwrite", "node", nodeName, label}
	_, err := runCommand(kubectlPath, labelArgs)
	if err != nil {
		log.Errorf("failed to label node %v", nodeName)
		return err
	}
	return nil
}

func annotateNode(kubectlPath string, nodeName string, annotations map[string]string) error {
	annotateArgs := []string{"annotate", "--overwrite", "node", nodeName}
	for k, v := range annotations {
		annotateArgs = append(annotateArgs, fmt.Sprintf("%v=%v", k, v))
	}
	_, err := runCommand(kubectlPath, annotateArgs)
	if err != nil {
		log.Errorf("failed to annotate node %v", nodeName)
		return err
	}
	return nil
}

func getNodesByAnnotationKeys(kubeClient kubernetes.Interface, keys ...string) (map[string]map[string]string, error) {
	results := make(map[string]map[string]string, 0)

	nodes, err := kubeClient.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return results, err
	}

	for _, node := range nodes.Items {
		annotations := node.GetAnnotations()
		resultValues := make(map[string]string)
		for _, k := range keys {
			if v, ok := annotations[k]; ok {
				resultValues[k] = v
			}
		}
		if len(resultValues) > 0 {
			results[node.Name] = resultValues
		}
	}
	return results, nil
}

// drainNodeUtil cordons and drains a node.
func drainNodeUtil(node *v1.Node, DrainTimeout int, client kubernetes.Interface) error {
	var err error = nil
	if client == nil {
		return fmt.Errorf("K8sClient not set")
	}

	if node == nil {
		return fmt.Errorf("node not set")
	}

	if _, ok := getNodeByName(client, node.Name); !ok {
		return fmt.Errorf("node not found")
	}

	helper := &drain.Helper{
		Ctx:                 context.Background(),
		Client:              client,
		Force:               true,
		GracePeriodSeconds:  -1,
		IgnoreAllDaemonSets: true,
		Out:                 os.Stdout,
		ErrOut:              os.Stdout,
		DeleteEmptyDirData:  true,
		Timeout:             time.Duration(DrainTimeout) * time.Second,
	}

	if err = drain.RunCordonOrUncordon(helper, node, true); err != nil {
		if apierrors.IsNotFound(err) {
			return err
		}
		err = fmt.Errorf("error cordoning node: %v", err)
		return err
	}

	if err = drain.RunNodeDrain(helper, node.Name); err != nil {
		if apierrors.IsNotFound(err) {
			return err
		}
		return fmt.Errorf("error draining node: %v", err)
	}
	return err
}

// cordonNode marks a node unschedulable without draining it.
func cordonNode(client kubernetes.Interface, node *v1.Node) error {
	helper := &drain.Helper{
		Ctx:    context.Background(),
		Client: client,
		Out:    os.Stdout,
		ErrOut: os.Stdout,
	}
	if err := drain.RunCordonOrUncordon(helper, node.DeepCopy(), true); err != nil {
		return fmt.Errorf("error cordoning node: %v", err)
	}
	return nil
}

// getNodeFresh reads a node directly from the API server.
func getNodeFresh(client kubernetes.Interface, nodeName string) (v1.Node, error) {
	node, err := client.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		return v1.Node{}, err
	}
	return *node, nil
}

func isDaemonSetPod(pod *v1.Pod) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

const podListMaxRetries = 3

// listActivePodsOnNode returns non-daemonset, non-terminal pods scheduled on
// the given node. The List call is retried up to podListMaxRetries times with
// linear backoff to ride out transient API-server errors.
func listActivePodsOnNode(
	kubeClient kubernetes.Interface,
	nodeName string,
) ([]v1.Pod, error) {
	listOpts := metav1.ListOptions{
		FieldSelector: fmt.Sprintf("spec.nodeName=%s", nodeName),
	}

	var podList *v1.PodList
	var err error
	for attempt := 1; attempt <= podListMaxRetries; attempt++ {
		podList, err = kubeClient.CoreV1().Pods("").List(context.Background(), listOpts)
		if err == nil {
			break
		}
		log.Errorf("failed to list pods on node %s (attempt %d/%d): %v", nodeName, attempt, podListMaxRetries, err)
		if attempt < podListMaxRetries {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list pods on node %s after %d attempts: %v", nodeName, podListMaxRetries, err)
	}

	active := make([]v1.Pod, 0, len(podList.Items))
	for i := range podList.Items {
		pod := &podList.Items[i]
		if isDaemonSetPod(pod) {
			continue
		}
		if pod.Status.Phase == v1.PodSucceeded || pod.Status.Phase == v1.PodFailed {
			continue
		}
		active = append(active, *pod)
	}
	return active, nil
}

func deletePodsOnNode(
	kubeClient kubernetes.Interface,
	nodeName string,
	gracePeriodSeconds int64,
) (int, error) {
	pods, err := listActivePodsOnNode(kubeClient, nodeName)
	if err != nil {
		return 0, err
	}

	deleted := 0
	for i := range pods {
		pod := &pods[i]
		podGrace := gracePeriodSeconds
		if pod.Spec.TerminationGracePeriodSeconds != nil && *pod.Spec.TerminationGracePeriodSeconds < podGrace {
			podGrace = *pod.Spec.TerminationGracePeriodSeconds
		}

		log.Infof("deleting pod %s/%s on node %s (grace period: %ds)", pod.Namespace, pod.Name, nodeName, podGrace)
		if deletePodWithRetry(kubeClient, pod.Namespace, pod.Name, podGrace, podListMaxRetries) {
			deleted++
		}
	}
	return deleted, nil
}

func deletePodWithRetry(kubeClient kubernetes.Interface, namespace, name string, gracePeriodSeconds int64, maxRetries int) bool {
	deleteOpts := metav1.DeleteOptions{
		GracePeriodSeconds: &gracePeriodSeconds,
	}
	for attempt := 1; attempt <= maxRetries; attempt++ {
		err := kubeClient.CoreV1().Pods(namespace).Delete(context.Background(), name, deleteOpts)
		if err == nil {
			return true
		}
		log.Errorf("failed to delete pod %s/%s (attempt %d/%d): %v", namespace, name, attempt, maxRetries, err)
		if attempt < maxRetries {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
	}
	return false
}

func countActivePods(kubeClient kubernetes.Interface, nodeName string) int {
	pods, err := listActivePodsOnNode(kubeClient, nodeName)
	if err != nil {
		return -1
	}
	return len(pods)
}

// waitForPodsToBeDeletedPollInterval is the polling cadence used by waitForPodsToBeDeleted.
var waitForPodsToBeDeletedPollInterval = 5 * time.Second

// waitForPodsToBeDeleted polls every waitForPodsToBeDeletedPollInterval until all
// non-daemonset pods on the node are deleted, or
// until the timeout expires. Returns true if all such pods are gone within the
// timeout, false otherwise.
func waitForPodsToBeDeleted(kubeClient kubernetes.Interface, nodeName string, timeout time.Duration) bool {
	if timeout <= 0 {
		return countActivePods(kubeClient, nodeName) == 0
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if countActivePods(kubeClient, nodeName) == 0 {
			return true
		}
		time.Sleep(waitForPodsToBeDeletedPollInterval)
	}
	return countActivePods(kubeClient, nodeName) == 0
}

func deleteNodeUtil(node *v1.Node, client kubernetes.Interface) error {

	var err error = nil

	if _, ok := getNodeByName(client, node.Name); !ok {
		return fmt.Errorf("node not found")
	}

	err = client.CoreV1().Nodes().Delete(context.Background(), node.Name, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("failed to delete node %q: %v", node.Name, err)
	}

	return nil
}
