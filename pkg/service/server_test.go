package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apimachinery_v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/autoscaling"
	"github.com/aws/aws-sdk-go/service/elb"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/pkg/errors"
	"golang.org/x/sync/semaphore"
	"k8s.io/client-go/kubernetes/fake"
)

func init() {
	ThreadJitterRangeSeconds = 0
	IterationJitterRangeSeconds = 0
	WaiterMinDelay = 1 * time.Second
	WaiterMaxDelay = 2 * time.Second
	WaiterMaxAttempts = 3
	NodeAgeCacheTTL = 100
	waitForPodsToBeDeletedPollInterval = 10 * time.Millisecond
	EscalateDrainFailureWaitSlackSeconds = 30
}

func _completeEventAfter(event *LifecycleEvent, t time.Duration) {
	time.Sleep(t)
	event.SetEventCompleted(true)
}

func _newBasicContext() ManagerContext {
	return ManagerContext{
		KubectlLocalPath:          stubKubectlPathSuccess,
		QueueName:                 "my-queue",
		Region:                    "us-west-2",
		DrainTimeoutSeconds:       1,
		DrainRetryAttempts:        3,
		PollingIntervalSeconds:    1,
		MaxDrainConcurrency:       semaphore.NewWeighted(32),
		MaxTimeToProcessSeconds:   3600,
		MaxTerminationGracePeriod: 900,
	}
}

func Test_RejectHandler(t *testing.T) {
	t.Log("Test_RejectHandler: should handle rejections")
	var (
		sqsStubber = &stubSQS{}
	)

	asgStubber := &stubAutoscaling{
		lifecycleHooks: []*autoscaling.LifecycleHook{
			{
				AutoScalingGroupName: aws.String("my-asg"),
				HeartbeatTimeout:     aws.Int64(60),
			},
		},
	}

	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          sqsStubber,
		KubernetesClient:   fake.NewSimpleClientset(),
	}
	ctx := _newBasicContext()

	fakeMessage := &sqs.Message{
		// invalid instance id
		Body:          aws.String(`{"LifecycleHookName":"my-hook","AccountId":"12345689012","RequestId":"63f5b5c2-58b3-0574-b7d5-b3162d0268f0","LifecycleTransition":"autoscaling:EC2_INSTANCE_TERMINATING","AutoScalingGroupName":"my-asg","Service":"AWS Auto Scaling","Time":"2019-09-27T02:39:14.183Z","EC2InstanceId":"","LifecycleActionToken":"cc34960c-1e41-4703-a665-bdb3e5b81ad3"}`),
		ReceiptHandle: aws.String("MbZj6wDWli+JvwwJaBV+3dcjk2YW2vA3+STFFljTM8tJJg6HRG6PYSasuWXPJB+Cw="),
	}

	mgr := New(auth, ctx)
	_, err := mgr.newEvent(fakeMessage, "some-queue")
	if err == nil {
		t.Fatalf("expected rejected events: %v, got: %v", 1, mgr.rejectedEvents)
	}
}

func Test_FailHandler(t *testing.T) {
	t.Log("Test_FailHandler: should handle failures")
	var (
		sqsStubber = &stubSQS{}
	)

	asgStubber := &stubAutoscaling{
		lifecycleHooks: []*autoscaling.LifecycleHook{
			{
				AutoScalingGroupName: aws.String("my-asg"),
				HeartbeatTimeout:     aws.Int64(60),
			},
		},
	}

	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          sqsStubber,
		KubernetesClient:   fake.NewSimpleClientset(),
	}
	ctx := _newBasicContext()

	event := &LifecycleEvent{
		LifecycleHookName:    "my-hook",
		AccountID:            "12345689012",
		RequestID:            "63f5b5c2-58b3-0574-b7d5-b3162d0268f0",
		LifecycleTransition:  "autoscaling:EC2_INSTANCE_TERMINATING",
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-123486890234",
		LifecycleActionToken: "cc34960c-1e41-4703-a665-bdb3e5b81ad3",
		receiptHandle:        "MbZj6wDWli+JvwwJaBV+3dcjk2YW2vA3+STFFljTM8tJJg6HRG6PYSasuWXPJB+Cw=",
		heartbeatInterval:    2,
		startTime:            time.Now().Add(time.Duration(-1) * time.Second),
	}

	mgr := New(auth, ctx)
	err := errors.New("some error occured")
	mgr.FailEvent(err, event, true)

	expectedFailedEvents := 1
	if mgr.failedEvents != expectedFailedEvents {
		t.Fatalf("expected failed events: %v, got: %v", expectedFailedEvents, mgr.failedEvents)
	}

	expectedDeleteMessageEvents := 1
	if sqsStubber.timesCalledDeleteMessage != expectedDeleteMessageEvents {
		t.Fatalf("expected deleted events: %v, got: %v", expectedDeleteMessageEvents, sqsStubber.timesCalledDeleteMessage)
	}

	expectedEventCompleted := true
	if event.eventCompleted != expectedEventCompleted {
		t.Fatalf("expected event completed: %v, got: %v", expectedEventCompleted, event.eventCompleted)
	}
}

func Test_Process(t *testing.T) {
	t.Log("Test_Process: should process events")
	asgStubber := &stubAutoscaling{}
	sqsStubber := &stubSQS{}
	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          sqsStubber,
		KubernetesClient:   fake.NewSimpleClientset(),
	}
	ctx := _newBasicContext()

	fakeNodes := []v1.Node{
		{
			Spec: v1.NodeSpec{
				ProviderID: "aws:///us-west-2a/i-123486890234",
			},
		},
		{
			Spec: v1.NodeSpec{
				ProviderID: "aws:///us-west-2c/i-22222222222222222",
			},
		},
	}

	for _, node := range fakeNodes {
		auth.KubernetesClient.CoreV1().Nodes().Create(context.Background(), &node, apimachinery_v1.CreateOptions{})
	}

	event := &LifecycleEvent{
		LifecycleHookName:    "my-hook",
		AccountID:            "12345689012",
		RequestID:            "63f5b5c2-58b3-0574-b7d5-b3162d0268f0",
		LifecycleTransition:  "autoscaling:EC2_INSTANCE_TERMINATING",
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-123486890234",
		LifecycleActionToken: "cc34960c-1e41-4703-a665-bdb3e5b81ad3",
		receiptHandle:        "MbZj6wDWli+JvwwJaBV+3dcjk2YW2vA3+STFFljTM8tJJg6HRG6PYSasuWXPJB+Cw=",
		heartbeatInterval:    2,
	}

	g := New(auth, ctx)
	g.Process(event)

	if event.drainCompleted != true {
		t.Fatal("handleEvent: expected drainCompleted to be true, got: false")
	}

	if asgStubber.timesCalledCompleteLifecycleAction != 1 {
		t.Fatalf("Process: expected timesCalledCompleteLifecycleAction to be 1, got: %v", asgStubber.timesCalledCompleteLifecycleAction)
	}

	if sqsStubber.timesCalledDeleteMessage != 1 {
		t.Fatalf("Process: expected timesCalledDeleteMessage to be 1, got: %v", sqsStubber.timesCalledDeleteMessage)
	}
}

func Test_HandleEvent(t *testing.T) {
	t.Log("Test_HandleEvent: should successfully handle events")
	asgStubber := &stubAutoscaling{}
	sqsStubber := &stubSQS{}
	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          sqsStubber,
		KubernetesClient:   fake.NewSimpleClientset(),
	}
	ctx := _newBasicContext()

	fakeNodes := []v1.Node{
		{
			Spec: v1.NodeSpec{
				ProviderID: "aws:///us-west-2a/i-123486890234",
			},
		},
		{
			Spec: v1.NodeSpec{
				ProviderID: "aws:///us-west-2c/i-22222222222222222",
			},
		},
	}

	for _, node := range fakeNodes {
		auth.KubernetesClient.CoreV1().Nodes().Create(context.Background(), &node, apimachinery_v1.CreateOptions{})
	}

	event := &LifecycleEvent{
		LifecycleHookName:    "my-hook",
		AccountID:            "12345689012",
		RequestID:            "63f5b5c2-58b3-0574-b7d5-b3162d0268f0",
		LifecycleTransition:  "autoscaling:EC2_INSTANCE_TERMINATING",
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-123486890234",
		LifecycleActionToken: "cc34960c-1e41-4703-a665-bdb3e5b81ad3",
		receiptHandle:        "MbZj6wDWli+JvwwJaBV+3dcjk2YW2vA3+STFFljTM8tJJg6HRG6PYSasuWXPJB+Cw=",
		heartbeatInterval:    3,
	}

	g := New(auth, ctx)
	err := g.handleEvent(event)
	if err != nil {
		t.Fatalf("handleEvent: expected error not to have occured, %v", err)
	}

	if event.drainCompleted != true {
		t.Fatal("handleEvent: expected drainCompleted to be true, got: false")
	}
}

func Test_HandleEventWithDeregister(t *testing.T) {
	t.Log("Test_HandleEvent: should successfully handle events")
	var (
		asgStubber       = &stubAutoscaling{}
		sqsStubber       = &stubSQS{}
		arn              = "arn:aws:elasticloadbalancing:us-west-2:0000000000:targetgroup/targetgroup-name/some-id"
		elbName          = "my-classic-elb"
		instanceID       = "i-123486890234"
		port       int64 = 122233
	)

	elbv2Stubber := &stubELBv2{
		targetHealthDescriptions: []*elbv2.TargetHealthDescription{
			{
				Target: &elbv2.TargetDescription{
					Id:   aws.String(instanceID),
					Port: aws.Int64(port),
				},
				TargetHealth: &elbv2.TargetHealth{
					State: aws.String(elbv2.TargetHealthStateEnumUnused),
				},
			},
		},
		targetGroups: []*elbv2.TargetGroup{
			{
				TargetGroupArn: aws.String(arn),
			},
		},
	}

	elbStubber := &stubELB{
		loadBalancerDescriptions: []*elb.LoadBalancerDescription{
			{
				LoadBalancerName: aws.String(elbName),
			},
		},
		instanceStates: []*elb.InstanceState{
			{
				InstanceId: aws.String(instanceID),
				State:      aws.String("OutOfService"),
			},
		},
	}

	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          sqsStubber,
		ELBv2Client:        elbv2Stubber,
		ELBClient:          elbStubber,
		KubernetesClient:   fake.NewSimpleClientset(),
	}

	ctx := _newBasicContext()
	ctx.WithDeregister = true
	ctx.DeregisterTargetTypes = []string{TargetTypeClassicELB.String(), TargetTypeTargetGroup.String()}

	fakeNodes := []v1.Node{
		{
			Spec: v1.NodeSpec{
				ProviderID: fmt.Sprintf("aws:///us-west-2a/%v", instanceID),
			},
		},
		{
			Spec: v1.NodeSpec{
				ProviderID: "aws:///us-west-2c/i-22222222222222222",
			},
		},
	}

	for _, node := range fakeNodes {
		auth.KubernetesClient.CoreV1().Nodes().Create(context.Background(), &node, apimachinery_v1.CreateOptions{})
	}

	event := &LifecycleEvent{
		LifecycleHookName:    "my-hook",
		AccountID:            "12345689012",
		RequestID:            "63f5b5c2-58b3-0574-b7d5-b3162d0268f0",
		LifecycleTransition:  "autoscaling:EC2_INSTANCE_TERMINATING",
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        instanceID,
		LifecycleActionToken: "cc34960c-1e41-4703-a665-bdb3e5b81ad3",
		receiptHandle:        "MbZj6wDWli+JvwwJaBV+3dcjk2YW2vA3+STFFljTM8tJJg6HRG6PYSasuWXPJB+Cw=",
		heartbeatInterval:    3,
	}

	g := New(auth, ctx)
	err := g.handleEvent(event)
	if err != nil {
		t.Fatalf("handleEvent: expected error not to have occured, %v", err)
	}

	if event.drainCompleted != true {
		t.Fatal("handleEvent: expected drainCompleted to be true, got: false")
	}

	if event.deregisterCompleted != true {
		t.Fatal("handleEvent: expected deregisterCompleted to be true, got: false")
	}
}

func Test_HandleEventWithDeregisterError(t *testing.T) {
	t.Log("Test_HandleEvent: should successfully handle events")
	var (
		asgStubber       = &stubAutoscaling{}
		sqsStubber       = &stubSQS{}
		arn              = "arn:aws:elasticloadbalancing:us-west-2:0000000000:targetgroup/targetgroup-name/some-id"
		elbName          = "my-classic-elb"
		instanceID       = "i-123486890234"
		port       int64 = 122233
	)

	elbv2Stubber := &stubErrorELBv2{
		targetHealthDescriptions: []*elbv2.TargetHealthDescription{
			{
				Target: &elbv2.TargetDescription{
					Id:   aws.String(instanceID),
					Port: aws.Int64(port),
				},
				TargetHealth: &elbv2.TargetHealth{
					State: aws.String(elbv2.TargetHealthStateEnumUnused),
				},
			},
		},
		targetGroups: []*elbv2.TargetGroup{
			{
				TargetGroupArn: aws.String(arn),
			},
		},
		failHint: elb.ErrCodeAccessPointNotFoundException,
	}

	elbStubber := &stubErrorELB{
		loadBalancerDescriptions: []*elb.LoadBalancerDescription{
			{
				LoadBalancerName: aws.String(elbName),
			},
		},
		instanceStates: []*elb.InstanceState{
			{
				InstanceId: aws.String(instanceID),
				State:      aws.String("OutOfService"),
			},
		},
		failHint: "some-other-error",
	}

	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          sqsStubber,
		ELBv2Client:        elbv2Stubber,
		ELBClient:          elbStubber,
		KubernetesClient:   fake.NewSimpleClientset(),
	}

	ctx := _newBasicContext()
	ctx.WithDeregister = true
	ctx.DeregisterTargetTypes = []string{TargetTypeClassicELB.String(), TargetTypeTargetGroup.String()}

	fakeNodes := []v1.Node{
		{
			Spec: v1.NodeSpec{
				ProviderID: fmt.Sprintf("aws:///us-west-2a/%v", instanceID),
			},
		},
		{
			Spec: v1.NodeSpec{
				ProviderID: "aws:///us-west-2c/i-22222222222222222",
			},
		},
	}

	for _, node := range fakeNodes {
		auth.KubernetesClient.CoreV1().Nodes().Create(context.Background(), &node, apimachinery_v1.CreateOptions{})
	}

	event := &LifecycleEvent{
		LifecycleHookName:    "my-hook",
		AccountID:            "12345689012",
		RequestID:            "63f5b5c2-58b3-0574-b7d5-b3162d0268f0",
		LifecycleTransition:  "autoscaling:EC2_INSTANCE_TERMINATING",
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        instanceID,
		LifecycleActionToken: "cc34960c-1e41-4703-a665-bdb3e5b81ad3",
		receiptHandle:        "MbZj6wDWli+JvwwJaBV+3dcjk2YW2vA3+STFFljTM8tJJg6HRG6PYSasuWXPJB+Cw=",
		heartbeatInterval:    3,
	}

	g := New(auth, ctx)
	err := g.handleEvent(event)
	if err == nil {
		t.Fatalf("handleEvent: expected error but did not get an error")
	}
}

func Test_Poller(t *testing.T) {
	t.Log("Test_Poller: should deliver messages from sqs to channel")
	var (
		fakeQueueName   = "my-queue"
		fakeMessageBody = "message-body"
		fakeEventStream = make(chan *sqs.Message, 0)
	)
	sqsStubber := &stubSQS{
		FakeQueueName: fakeQueueName,
		FakeQueueMessages: []*sqs.Message{
			{
				Body: aws.String(fakeMessageBody),
			},
		},
	}

	auth := Authenticator{
		SQSClient: sqsStubber,
	}

	ctx := _newBasicContext()

	mgr := New(auth, ctx)
	mgr.eventStream = fakeEventStream

	go mgr.newPoller()
	time.Sleep(time.Duration(1) * time.Second)

	if sqsStubber.timesCalledReceiveMessage == 0 {
		t.Fatalf("expected timesCalledReceiveMessage: N>0, got: 0")
	}

	message := <-fakeEventStream
	if aws.StringValue(message.Body) != fakeMessageBody {
		t.Fatalf("expected message body: %v, got: %v", fakeMessageBody, message.Body)
	}
}

func Test_Worker(t *testing.T) {
	t.Log("Test_Worker: should start processing messages")
	var (
		sqsStubber = &stubSQS{}
	)

	asgStubber := &stubAutoscaling{
		lifecycleHooks: []*autoscaling.LifecycleHook{
			{
				AutoScalingGroupName: aws.String("my-asg"),
				HeartbeatTimeout:     aws.Int64(60),
			},
		},
	}

	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          sqsStubber,
		KubernetesClient:   fake.NewSimpleClientset(),
	}

	ctx := _newBasicContext()

	fakeNodes := []v1.Node{
		{
			Spec: v1.NodeSpec{
				ProviderID: "aws:///us-west-2a/i-123486890234",
			},
		},
		{
			Spec: v1.NodeSpec{
				ProviderID: "aws:///us-west-2c/i-22222222222222222",
			},
		},
	}

	for _, node := range fakeNodes {
		auth.KubernetesClient.CoreV1().Nodes().Create(context.Background(), &node, apimachinery_v1.CreateOptions{})
	}

	fakeMessage := &sqs.Message{
		Body:          aws.String(`{"LifecycleHookName":"my-hook","AccountId":"12345689012","RequestId":"63f5b5c2-58b3-0574-b7d5-b3162d0268f0","LifecycleTransition":"autoscaling:EC2_INSTANCE_TERMINATING","AutoScalingGroupName":"my-asg","Service":"AWS Auto Scaling","Time":"2019-09-27T02:39:14.183Z","EC2InstanceId":"i-123486890234","LifecycleActionToken":"cc34960c-1e41-4703-a665-bdb3e5b81ad3"}`),
		ReceiptHandle: aws.String("MbZj6wDWli+JvwwJaBV+3dcjk2YW2vA3+STFFljTM8tJJg6HRG6PYSasuWXPJB+Cw="),
	}

	mgr := New(auth, ctx)
	event, err := mgr.newEvent(fakeMessage, "some-queue")
	if err != nil {
		t.Fatalf("failed to create event: %v", err)
	}

	mgr.Process(event)
	expectedCompletedEvents := 1

	if mgr.completedEvents != expectedCompletedEvents {
		t.Fatalf("expected completed events: %v, got: %v", expectedCompletedEvents, mgr.completedEvents)
	}

}

func Test_EscalateDrainFailureSuccess(t *testing.T) {
	t.Log("Test_EscalateDrainFailureSuccess: drain failed -> escalation force-deletes pods, returns nil")
	kubeClient := fake.NewSimpleClientset()

	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	pod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Spec:       v1.PodSpec{NodeName: "test-node"},
	}
	kubeClient.CoreV1().Pods("default").Create(context.Background(), pod, apimachinery_v1.CreateOptions{})

	event := &LifecycleEvent{
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-1234567890",
		LifecycleHookName:    "my-hook",
		referencedNode:       *node,
	}

	if err := escalateDrainFailure(event, kubeClient, 1); err != nil {
		t.Fatalf("expected escalateDrainFailure to succeed, got: %v", err)
	}

	pods, _ := kubeClient.CoreV1().Pods("default").List(context.Background(), apimachinery_v1.ListOptions{})
	if len(pods.Items) != 0 {
		t.Fatalf("expected pod to be deleted by escalation, but %d pods remain", len(pods.Items))
	}
}

func Test_EscalateDrainFailureDaemonSetSurvives(t *testing.T) {
	t.Log("Test_EscalateDrainFailureDaemonSetSurvives: DaemonSet pods are not deleted during escalation")
	kubeClient := fake.NewSimpleClientset()

	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	dsPod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{
			Name:      "ds-pod",
			Namespace: "kube-system",
			OwnerReferences: []apimachinery_v1.OwnerReference{
				{Kind: "DaemonSet", Name: "my-ds", APIVersion: "apps/v1"},
			},
		},
		Spec: v1.PodSpec{NodeName: "test-node"},
	}
	kubeClient.CoreV1().Pods("kube-system").Create(context.Background(), dsPod, apimachinery_v1.CreateOptions{})

	regularPod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "regular-pod", Namespace: "default"},
		Spec:       v1.PodSpec{NodeName: "test-node"},
	}
	kubeClient.CoreV1().Pods("default").Create(context.Background(), regularPod, apimachinery_v1.CreateOptions{})

	event := &LifecycleEvent{
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-1234567890",
		LifecycleHookName:    "my-hook",
		referencedNode:       *node,
	}

	if err := escalateDrainFailure(event, kubeClient, 1); err != nil {
		t.Fatalf("expected escalateDrainFailure to succeed, got: %v", err)
	}

	dsPods, _ := kubeClient.CoreV1().Pods("kube-system").List(context.Background(), apimachinery_v1.ListOptions{})
	if len(dsPods.Items) != 1 {
		t.Fatalf("expected daemonset pod to survive escalation, got %d pods", len(dsPods.Items))
	}
	regularPods, _ := kubeClient.CoreV1().Pods("default").List(context.Background(), apimachinery_v1.ListOptions{})
	if len(regularPods.Items) != 0 {
		t.Fatalf("expected regular pod to be deleted by escalation, got %d pods", len(regularPods.Items))
	}
}

func Test_EscalateDrainFailureGracePeriodZero(t *testing.T) {
	t.Log("Test_EscalateDrainFailureGracePeriodZero: when grace period <= 0, escalation refuses to run and returns an error")
	kubeClient := fake.NewSimpleClientset()
	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	event := &LifecycleEvent{
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-1234567890",
		LifecycleHookName:    "my-hook",
		referencedNode:       *node,
	}

	if err := escalateDrainFailure(event, kubeClient, 0); err == nil {
		t.Fatal("expected escalateDrainFailure to return an error when grace period is 0, got nil")
	}
}

func Test_EscalateDrainFailureNegativeGrace(t *testing.T) {
	t.Log("Test_EscalateDrainFailureNegativeGrace: negative max-termination-grace-period is treated as disabled")
	kubeClient := fake.NewSimpleClientset()
	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	event := &LifecycleEvent{
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-1234567890",
		LifecycleHookName:    "my-hook",
		referencedNode:       *node,
	}

	if err := escalateDrainFailure(event, kubeClient, -1); err == nil {
		t.Fatal("expected escalateDrainFailure to return an error when grace period is negative, got nil")
	}
}

func Test_EscalateDrainFailurePodsRemainAfterDelete(t *testing.T) {
	t.Log("Test_EscalateDrainFailurePodsRemainAfterDelete: simulates stubborn pod — DELETE succeeds but pod never leaves the API (wait times out)")
	defer func() { EscalateDrainFailureWaitSlackSeconds = 30 }()
	EscalateDrainFailureWaitSlackSeconds = 0

	kubeClient := fake.NewSimpleClientset()
	kubeClient.PrependReactor("delete", "pods", func(action k8stesting.Action) (handled bool, ret runtime.Object, err error) {
		// Succeed without removing the pod from the fake store (stubborn pod / broken API semantics).
		return true, nil, nil
	})

	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	pod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "stuck-pod", Namespace: "default"},
		Spec:       v1.PodSpec{NodeName: "test-node"},
		Status:     v1.PodStatus{Phase: v1.PodRunning},
	}
	kubeClient.CoreV1().Pods("default").Create(context.Background(), pod, apimachinery_v1.CreateOptions{})

	event := &LifecycleEvent{
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-1234567890",
		LifecycleHookName:    "my-hook",
		referencedNode:       *node,
	}

	err := escalateDrainFailure(event, kubeClient, 2)
	if err == nil {
		t.Fatal("expected escalateDrainFailure to fail when pods never disappear, got nil")
	}
}

func Test_EscalateDrainFailureProductionLikeGraceHappyPath(t *testing.T) {
	t.Log("Test_EscalateDrainFailureProductionLikeGraceHappyPath: max grace 900 with pod TGP 1200 — DELETE caps at 900, fake removes pod immediately so wait succeeds (e2e stubborn-wait is integration-only)")
	kubeClient := fake.NewSimpleClientset()

	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	longGrace := int64(1200)
	pod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "long-tgp-pod", Namespace: "default"},
		Spec:       v1.PodSpec{NodeName: "test-node", TerminationGracePeriodSeconds: &longGrace},
		Status:     v1.PodStatus{Phase: v1.PodRunning},
	}
	kubeClient.CoreV1().Pods("default").Create(context.Background(), pod, apimachinery_v1.CreateOptions{})

	event := &LifecycleEvent{
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        "i-1234567890",
		LifecycleHookName:    "my-hook",
		referencedNode:       *node,
	}

	if err := escalateDrainFailure(event, kubeClient, 900); err != nil {
		t.Fatalf("expected escalation to succeed when API removes pod after delete: %v", err)
	}
}

func Test_WaitForPodsToBeDeletedAlreadyGone(t *testing.T) {
	t.Log("Test_WaitForPodsToBeDeletedAlreadyGone: returns true immediately when no pods exist")
	kubeClient := fake.NewSimpleClientset()
	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	if !waitForPodsToBeDeleted(kubeClient, "test-node", 1*time.Second) {
		t.Fatal("expected waitForPodsToBeDeleted to return true when there are no active pods")
	}
}

func Test_WaitForPodsToBeDeletedTimeout(t *testing.T) {
	t.Log("Test_WaitForPodsToBeDeletedTimeout: returns false when a pod is still present after the timeout")
	kubeClient := fake.NewSimpleClientset()
	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})
	pod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "stuck-pod", Namespace: "default"},
		Spec:       v1.PodSpec{NodeName: "test-node"},
	}
	kubeClient.CoreV1().Pods("default").Create(context.Background(), pod, apimachinery_v1.CreateOptions{})

	if waitForPodsToBeDeleted(kubeClient, "test-node", 50*time.Millisecond) {
		t.Fatal("expected waitForPodsToBeDeleted to return false while the pod is still present")
	}
}

func Test_WaitForPodsToBeDeletedIgnoresSucceededPods(t *testing.T) {
	t.Log("Test_WaitForPodsToBeDeletedIgnoresSucceededPods: terminal pods are not counted as active")
	kubeClient := fake.NewSimpleClientset()
	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})
	pod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "done-pod", Namespace: "default"},
		Spec:       v1.PodSpec{NodeName: "test-node"},
		Status:     v1.PodStatus{Phase: v1.PodSucceeded},
	}
	kubeClient.CoreV1().Pods("default").Create(context.Background(), pod, apimachinery_v1.CreateOptions{})

	if !waitForPodsToBeDeleted(kubeClient, "test-node", 500*time.Millisecond) {
		t.Fatal("expected waitForPodsToBeDeleted true when only succeeded pods exist on node")
	}
}

func Test_WaitForPodsToBeDeletedZeroTimeoutWithRunningPod(t *testing.T) {
	t.Log("Test_WaitForPodsToBeDeletedZeroTimeoutWithRunningPod: timeout<=0 performs a single check")
	kubeClient := fake.NewSimpleClientset()
	node := &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "test-node"},
		Spec:       v1.NodeSpec{ProviderID: "aws:///us-west-2a/i-1234567890"},
	}
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})
	pod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: "running-pod", Namespace: "default"},
		Spec:       v1.PodSpec{NodeName: "test-node"},
		Status:     v1.PodStatus{Phase: v1.PodRunning},
	}
	kubeClient.CoreV1().Pods("default").Create(context.Background(), pod, apimachinery_v1.CreateOptions{})

	if waitForPodsToBeDeleted(kubeClient, "test-node", 0) {
		t.Fatal("expected false for zero timeout while a running pod exists")
	}
}

func _newNodeInCondition(name, instanceID string, status v1.ConditionStatus) *v1.Node {
	return &v1.Node{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: name},
		Spec:       v1.NodeSpec{ProviderID: fmt.Sprintf("aws:///us-west-2a/%v", instanceID)},
		Status: v1.NodeStatus{
			Conditions: []v1.NodeCondition{{Type: v1.NodeReady, Status: status}},
		},
	}
}

func _newTerminationEvent(instanceID string, node *v1.Node) *LifecycleEvent {
	return &LifecycleEvent{
		LifecycleHookName:    "my-hook",
		AccountID:            "12345689012",
		RequestID:            "63f5b5c2-58b3-0574-b7d5-b3162d0268f0",
		LifecycleTransition:  "autoscaling:EC2_INSTANCE_TERMINATING",
		AutoScalingGroupName: "my-asg",
		EC2InstanceID:        instanceID,
		LifecycleActionToken: "cc34960c-1e41-4703-a665-bdb3e5b81ad3",
		receiptHandle:        "MbZj6wDWli+JvwwJaBV+3dcjk2YW2vA3+STFFljTM8tJJg6HRG6PYSasuWXPJB+Cw=",
		heartbeatInterval:    2,
		referencedNode:       *node,
	}
}

func _createPodOnNode(t *testing.T, kubeClient *fake.Clientset, namespace, name, nodeName string, owners ...apimachinery_v1.OwnerReference) {
	t.Helper()
	pod := &v1.Pod{
		ObjectMeta: apimachinery_v1.ObjectMeta{Name: name, Namespace: namespace, OwnerReferences: owners},
		Spec:       v1.PodSpec{NodeName: nodeName},
		Status:     v1.PodStatus{Phase: v1.PodRunning},
	}
	if _, err := kubeClient.CoreV1().Pods(namespace).Create(context.Background(), pod, apimachinery_v1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create pod %v: %v", name, err)
	}
}

// _podDeleteGracePeriods returns the grace period of every pod DELETE call, -1 when unset.
func _podDeleteGracePeriods(kubeClient *fake.Clientset) []int64 {
	periods := []int64{}
	for _, action := range kubeClient.Actions() {
		deleteAction, ok := action.(k8stesting.DeleteAction)
		if !ok || deleteAction.GetResource().Resource != "pods" {
			continue
		}
		grace := int64(-1)
		if opts := deleteAction.GetDeleteOptions(); opts.GracePeriodSeconds != nil {
			grace = *opts.GracePeriodSeconds
		}
		periods = append(periods, grace)
	}
	return periods
}

func _countEventsWithReason(t *testing.T, kubeClient *fake.Clientset, reason EventReason) int {
	t.Helper()
	events, err := kubeClient.CoreV1().Events(EventNamespace).List(context.Background(), apimachinery_v1.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list events: %v", err)
	}
	count := 0
	for _, e := range events.Items {
		if e.Reason == string(reason) {
			count++
		}
	}
	return count
}

func _nodeExists(kubeClient *fake.Clientset, name string) bool {
	_, err := kubeClient.CoreV1().Nodes().Get(context.Background(), name, apimachinery_v1.GetOptions{})
	return err == nil
}

// _handleEventWithin fails the test if handleEvent does not return within d.
func _handleEventWithin(t *testing.T, mgr *Manager, event *LifecycleEvent, d time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- mgr.handleEvent(event) }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("handleEvent did not return within %v", d)
		return nil
	}
}

// _expectReleasedNotDeleted checks that an unknown node's hook was released without
// lifecycle-manager deleting the node, force-deleting pods, escalating, or re-reading the node.
func _expectReleasedNotDeleted(t *testing.T, kubeClient *fake.Clientset, nodeName string) {
	t.Helper()
	// checked before this helper issues reads of its own
	for _, action := range kubeClient.Actions() {
		if action.GetVerb() == "get" && action.GetResource().Resource == "nodes" {
			t.Fatal("expected the decision to use the event's node snapshot, not a fresh read")
		}
	}
	if !_nodeExists(kubeClient, nodeName) {
		t.Fatal("expected the node object to be left for Kubernetes to remove")
	}
	if n := _countEventsWithReason(t, kubeClient, EventReasonUnknownNodeReleased); n != 1 {
		t.Fatalf("expected 1 %v event, got: %v", EventReasonUnknownNodeReleased, n)
	}
	if n := _countEventsWithReason(t, kubeClient, EventReasonGracefulPodDeletionAfterDrainFailed); n != 0 {
		t.Fatalf("expected no escalation, got %v %v events", n, EventReasonGracefulPodDeletionAfterDrainFailed)
	}
	for _, grace := range _podDeleteGracePeriods(kubeClient) {
		if grace == 0 {
			t.Fatal("expected no pod to be force-deleted with grace 0")
		}
	}
}

func Test_ProcessUnknownNodeZeroTimeoutReleasesHook(t *testing.T) {
	t.Log("Test_ProcessUnknownNodeZeroTimeoutReleasesHook: with drain-timeout-unknown 0 the node is cordoned and the hook released with CONTINUE, no drain, pods and node left in place")
	var (
		instanceID = "i-123486890234"
		nodeName   = "unknown-node"
		asgStubber = &stubAutoscaling{}
		kubeClient = fake.NewSimpleClientset()
	)

	node := _newNodeInCondition(nodeName, instanceID, v1.ConditionUnknown)
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})
	_createPodOnNode(t, kubeClient, "default", "workload-pod", nodeName)

	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          &stubSQS{},
		KubernetesClient:   kubeClient,
	}
	mgr := New(auth, _newBasicContext())
	event := _newTerminationEvent(instanceID, node)

	mgr.Process(event)

	if mgr.completedEvents != 1 {
		t.Fatalf("expected 1 completed event, got: %v", mgr.completedEvents)
	}
	if asgStubber.lastCompleteAction != ContinueAction {
		t.Fatalf("expected lifecycle action %v, got: %v", ContinueAction, asgStubber.lastCompleteAction)
	}
	_expectReleasedNotDeleted(t, kubeClient, nodeName)
	if got := _podDeleteGracePeriods(kubeClient); len(got) != 0 {
		t.Fatalf("expected no pod deletes, got: %v", got)
	}
	if _, err := kubeClient.CoreV1().Pods("default").Get(context.Background(), "workload-pod", apimachinery_v1.GetOptions{}); err != nil {
		t.Fatalf("expected the workload pod to be left in place, got: %v", err)
	}
	cordoned := false
	for _, action := range kubeClient.Actions() {
		if action.GetSubresource() == "eviction" {
			t.Fatalf("expected no eviction calls, got: %v", action)
		}
		if action.GetVerb() == "patch" && action.GetResource().Resource == "nodes" {
			cordoned = true
		}
	}
	if !cordoned {
		t.Fatal("expected the node to be cordoned")
	}
}

func Test_ProcessUnknownNodeFailedDrainsReleaseHook(t *testing.T) {
	t.Log("Test_ProcessUnknownNodeFailedDrainsReleaseHook: drain attempts that time out are retried with the interval between them, then the hook is released without escalation")
	var (
		instanceID = "i-123486890234"
		nodeName   = "unknown-node"
		asgStubber = &stubAutoscaling{}
		kubeClient = fake.NewSimpleClientset()
	)
	// no eviction subresource, so the drain deletes pods directly
	kubeClient.Fake.Resources = []*apimachinery_v1.APIResourceList{
		{GroupVersion: "v1", APIResources: []apimachinery_v1.APIResource{{Name: "pods", Kind: "Pod"}}},
	}
	// pods never leave the API, as on a node whose kubelet stopped reporting
	kubeClient.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})

	node := _newNodeInCondition(nodeName, instanceID, v1.ConditionUnknown)
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})
	_createPodOnNode(t, kubeClient, "default", "workload-pod", nodeName)

	auth := Authenticator{
		ScalingGroupClient: asgStubber,
		SQSClient:          &stubSQS{},
		KubernetesClient:   kubeClient,
	}
	ctx := _newBasicContext()
	ctx.DrainTimeoutUnknownSeconds = 1
	ctx.DrainRetryIntervalSeconds = 1
	mgr := New(auth, ctx)
	event := _newTerminationEvent(instanceID, node)

	start := time.Now()
	mgr.Process(event)
	elapsed := time.Since(start)

	if asgStubber.lastCompleteAction != ContinueAction {
		t.Fatalf("expected lifecycle action %v, got: %v", ContinueAction, asgStubber.lastCompleteAction)
	}
	_expectReleasedNotDeleted(t, kubeClient, nodeName)
	if got := _podDeleteGracePeriods(kubeClient); len(got) != int(ctx.DrainRetryAttempts) {
		t.Fatalf("expected one pod delete per drain attempt (%v), got: %v", ctx.DrainRetryAttempts, got)
	}
	if minimum := time.Duration(ctx.DrainRetryAttempts-1) * time.Second; elapsed < minimum {
		t.Fatalf("expected at least %v of pauses between attempts, took %v", minimum, elapsed)
	}
}

func Test_HandleEventReadyNodeIsDrained(t *testing.T) {
	t.Log("Test_HandleEventReadyNodeIsDrained: ready node goes through the normal drain path")
	var (
		instanceID = "i-123486890234"
		nodeName   = "ready-node"
		kubeClient = fake.NewSimpleClientset()
	)

	node := _newNodeInCondition(nodeName, instanceID, v1.ConditionTrue)
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	auth := Authenticator{
		ScalingGroupClient: &stubAutoscaling{},
		SQSClient:          &stubSQS{},
		KubernetesClient:   kubeClient,
	}
	mgr := New(auth, _newBasicContext())
	event := _newTerminationEvent(instanceID, node)

	if err := _handleEventWithin(t, mgr, event, 10*time.Second); err != nil {
		t.Fatalf("expected handleEvent to succeed, got: %v", err)
	}
	if !event.drainCompleted {
		t.Fatal("expected ready node to be drained")
	}
	if n := _countEventsWithReason(t, kubeClient, EventReasonUnknownNodeReleased); n != 0 {
		t.Fatalf("expected no %v event for a ready node, got: %v", EventReasonUnknownNodeReleased, n)
	}
}

func Test_HandleEventSnapshotDecidesUnknownPath(t *testing.T) {
	t.Log("Test_HandleEventSnapshotDecidesUnknownPath: the event's node snapshot decides; an Unknown snapshot is released even if the node has since recovered, and a Ready snapshot is drained even if the node is now Unknown")
	var (
		instanceID = "i-123486890234"
		nodeName   = "changed-node"
	)

	for _, tc := range []struct {
		snapshot, current v1.ConditionStatus
		expectReleased    bool
	}{
		{snapshot: v1.ConditionUnknown, current: v1.ConditionTrue, expectReleased: true},
		{snapshot: v1.ConditionTrue, current: v1.ConditionUnknown, expectReleased: false},
	} {
		kubeClient := fake.NewSimpleClientset()
		kubeClient.CoreV1().Nodes().Create(context.Background(), _newNodeInCondition(nodeName, instanceID, tc.current), apimachinery_v1.CreateOptions{})
		auth := Authenticator{
			ScalingGroupClient: &stubAutoscaling{},
			SQSClient:          &stubSQS{},
			KubernetesClient:   kubeClient,
		}
		mgr := New(auth, _newBasicContext())
		event := _newTerminationEvent(instanceID, _newNodeInCondition(nodeName, instanceID, tc.snapshot))

		if err := _handleEventWithin(t, mgr, event, 10*time.Second); err != nil {
			t.Fatalf("snapshot %v: expected handleEvent to succeed, got: %v", tc.snapshot, err)
		}
		released := _countEventsWithReason(t, kubeClient, EventReasonUnknownNodeReleased) == 1
		if released != tc.expectReleased {
			t.Fatalf("snapshot %v, current %v: expected released=%v, got %v", tc.snapshot, tc.current, tc.expectReleased, released)
		}
		if tc.expectReleased {
			_expectReleasedNotDeleted(t, kubeClient, nodeName)
		} else if !event.drainCompleted {
			t.Fatalf("snapshot %v: expected the node to be drained", tc.snapshot)
		}
	}
}

func Test_HandleEventUnknownNodeSkipsDrainSemaphore(t *testing.T) {
	t.Log("Test_HandleEventUnknownNodeSkipsDrainSemaphore: unknown node completes even when every drain slot is taken")
	var (
		instanceID = "i-123486890234"
		nodeName   = "unknown-node"
		kubeClient = fake.NewSimpleClientset()
	)

	node := _newNodeInCondition(nodeName, instanceID, v1.ConditionUnknown)
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	auth := Authenticator{
		ScalingGroupClient: &stubAutoscaling{},
		SQSClient:          &stubSQS{},
		KubernetesClient:   kubeClient,
	}
	ctx := _newBasicContext()
	ctx.MaxDrainConcurrency = semaphore.NewWeighted(1)
	if !ctx.MaxDrainConcurrency.TryAcquire(1) {
		t.Fatal("failed to take the only drain slot")
	}
	mgr := New(auth, ctx)

	if err := _handleEventWithin(t, mgr, _newTerminationEvent(instanceID, node), 10*time.Second); err != nil {
		t.Fatalf("expected handleEvent to succeed, got: %v", err)
	}
	_expectReleasedNotDeleted(t, kubeClient, nodeName)
}

func Test_HandleEventUnknownNodeSkipsDeregistration(t *testing.T) {
	t.Log("Test_HandleEventUnknownNodeSkipsDeregistration: a drain attempt that succeeds (no evictable pods) still just releases the hook; with deregistration enabled no load balancer calls are made and the node is left in place")
	var (
		instanceID       = "i-123486890234"
		nodeName         = "unknown-node"
		arn              = "arn:aws:elasticloadbalancing:us-west-2:0000000000:targetgroup/targetgroup-name/some-id"
		port       int64 = 122233
		kubeClient       = fake.NewSimpleClientset()
	)

	elbv2Stubber := &stubELBv2{
		targetHealthDescriptions: []*elbv2.TargetHealthDescription{
			{
				Target:       &elbv2.TargetDescription{Id: aws.String(instanceID), Port: aws.Int64(port)},
				TargetHealth: &elbv2.TargetHealth{State: aws.String(elbv2.TargetHealthStateEnumHealthy)},
			},
		},
		targetGroups: []*elbv2.TargetGroup{{TargetGroupArn: aws.String(arn)}},
	}
	elbStubber := &stubELB{}

	node := _newNodeInCondition(nodeName, instanceID, v1.ConditionUnknown)
	kubeClient.CoreV1().Nodes().Create(context.Background(), node, apimachinery_v1.CreateOptions{})

	auth := Authenticator{
		ScalingGroupClient: &stubAutoscaling{},
		SQSClient:          &stubSQS{},
		ELBv2Client:        elbv2Stubber,
		ELBClient:          elbStubber,
		KubernetesClient:   kubeClient,
	}
	ctx := _newBasicContext()
	ctx.DrainTimeoutUnknownSeconds = 1
	ctx.WithDeregister = true
	ctx.DeregisterTargetTypes = []string{TargetTypeClassicELB.String(), TargetTypeTargetGroup.String()}
	mgr := New(auth, ctx)

	if err := _handleEventWithin(t, mgr, _newTerminationEvent(instanceID, node), 10*time.Second); err != nil {
		t.Fatalf("expected handleEvent to succeed, got: %v", err)
	}
	_expectReleasedNotDeleted(t, kubeClient, nodeName)
	if calls := elbv2Stubber.timesCalledDescribeTargetGroups + elbv2Stubber.timesCalledDescribeTargetHealth + elbv2Stubber.timesCalledDeregisterTargets; calls != 0 {
		t.Fatalf("expected no target group calls, got: %v", calls)
	}
	if calls := elbStubber.timesCalledDescribeLoadBalancers + elbStubber.timesCalledDescribeInstanceHealth + elbStubber.timesCalledDeregisterInstances; calls != 0 {
		t.Fatalf("expected no classic load balancer calls, got: %v", calls)
	}
}
