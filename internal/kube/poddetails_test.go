package kube

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func detailsPod(node string) *corev1.Pod {
	yes := true
	secs := int64(300)
	limit := resource.MustParse("1Gi")
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-7d9f-abc", Namespace: "shop",
			Labels:          map[string]string{"app": "web"},
			Annotations:     map[string]string{"a": "1", "b": "2"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-7d9f", Controller: &yes}}},
		Spec: corev1.PodSpec{
			NodeName: node, ServiceAccountName: "web-sa", NodeSelector: map[string]string{"nodepool": "apps"},
			Tolerations: []corev1.Toleration{
				{Key: "infra", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule},
				{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &secs},
			},
			Volumes: []corev1.Volume{
				{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-web-0"}}},
				{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "web-config"}}}},
				{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory, SizeLimit: &limit}}},
				{Name: "kube-api-access", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
					{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}}}}}},
			},
			Containers: []corev1.Container{{Name: "app", Image: "web:1.2"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: "10.0.0.7", PodIPs: []corev1.PodIP{{IP: "10.0.0.7"}}, HostIP: "10.0.1.1",
			QOSClass:          corev1.PodQOSBurstable,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Ready: true, RestartCount: 2, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		},
	}
}

func TestPodDetails(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ip-10-0-1-1", Labels: map[string]string{
		"karpenter.sh/nodepool": "apps", "node.kubernetes.io/instance-type": "m7i.large",
		"topology.kubernetes.io/zone": "eu-central-1b", "karpenter.sh/capacity-type": "spot"}}}
	c := &Cluster{Typed: kubefake.NewSimpleClientset(detailsPod("ip-10-0-1-1"), node)}
	d, err := c.PodDetails(context.Background(), "shop", "web-7d9f-abc")
	if err != nil {
		t.Fatal(err)
	}
	if d.ControlledBy == nil || d.ControlledBy.Kind != "replicasets.apps" || d.ControlledBy.Name != "web-7d9f" {
		t.Errorf("controlled by: %+v", d.ControlledBy)
	}
	if d.NodePool != "apps" || d.NodePoolSource != "karpenter.sh/nodepool" || d.InstanceType != "m7i.large" || d.Zone != "eu-central-1b" || d.CapacityType != "spot" {
		t.Errorf("node: pool=%q (%q) type=%q zone=%q capacity=%q", d.NodePool, d.NodePoolSource, d.InstanceType, d.Zone, d.CapacityType)
	}
	if d.ServiceAccount != "web-sa" || d.QoSClass != "Burstable" || d.Annotations != 2 || d.Health != Healthy || d.PodIPs[0] != "10.0.0.7" {
		t.Errorf("basics: %+v", d)
	}
	if got := strings.Join(d.Tolerations, " | "); got != "infra=true:NoSchedule | node.kubernetes.io/not-ready (Exists):NoExecute for 300s" {
		t.Errorf("tolerations: %s", got)
	}
	var types []string
	for _, g := range d.Volumes {
		types = append(types, g.Type)
	}
	if strings.Join(types, ",") != "Persistent Volume Claim,ConfigMap,Projected,Empty Dir" {
		t.Errorf("volume groups: %v", types)
	}
	if v := d.Volumes[0].Volumes[0]; v.Link == nil || v.Link.Kind != "persistentvolumeclaims" || v.Link.Name != "data-web-0" {
		t.Errorf("pvc link: %+v", v)
	}
	if v := d.Volumes[3].Volumes[0]; v.Source != "memory, limit 1Gi" {
		t.Errorf("emptyDir: %+v", v)
	}
	if c := d.Containers[0]; c.State != "running" || c.Restarts != 2 || !c.Ready {
		t.Errorf("container: %+v", c)
	}
}

// A pod whose node is gone still shows everything else, with the reason.
func TestPodDetailsNodeMissing(t *testing.T) {
	c := &Cluster{Typed: kubefake.NewSimpleClientset(detailsPod("gone-node"))}
	d, err := c.PodDetails(context.Background(), "shop", "web-7d9f-abc")
	if err != nil {
		t.Fatal(err)
	}
	if d.Node != "gone-node" || d.NodePool != "" || d.NodeError == "" || d.ServiceAccount != "web-sa" {
		t.Errorf("node missing: %+v", d)
	}
}

func TestPodDetailsFargateAndDefaults(t *testing.T) {
	p := detailsPod("fargate-ip-10-0-2-2")
	p.Spec.ServiceAccountName = ""
	p.OwnerReferences = nil
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "fargate-ip-10-0-2-2", Labels: map[string]string{"eks.amazonaws.com/compute-type": "fargate"}}}
	c := &Cluster{Typed: kubefake.NewSimpleClientset(p, node)}
	d, err := c.PodDetails(context.Background(), "shop", "web-7d9f-abc")
	if err != nil {
		t.Fatal(err)
	}
	if d.NodePool != "fargate" || d.ServiceAccount != "default" || d.ControlledBy != nil {
		t.Errorf("fargate/defaults: pool=%q sa=%q owner=%+v", d.NodePool, d.ServiceAccount, d.ControlledBy)
	}
}
