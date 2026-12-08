package kube

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PodDetails is the pod's Details tab: its properties (created, owner, node,
// service account, QoS, conditions, scheduling) plus where it runs -- the node's pool,
// instance type and zone -- and its volumes grouped by kind. Everything comes from the
// pod object and one read of its node; nothing here needs the metrics API.
type PodDetails struct {
	Name           string            `json:"name"`
	Namespace      string            `json:"namespace"`
	Created        time.Time         `json:"created"`
	Labels         map[string]string `json:"labels"`
	Annotations    int               `json:"annotations"`
	ControlledBy   *PodRef           `json:"controlledBy,omitempty"`
	Phase          string            `json:"phase"`
	Reason         string            `json:"reason,omitempty"`
	Health         Health            `json:"health"`
	Node           string            `json:"node,omitempty"`
	NodePool       string            `json:"nodePool,omitempty"`       // Karpenter NodePool, EKS nodegroup or "fargate"
	NodePoolSource string            `json:"nodePoolSource,omitempty"` // which label it came from
	InstanceType   string            `json:"instanceType,omitempty"`
	Zone           string            `json:"zone,omitempty"`
	CapacityType   string            `json:"capacityType,omitempty"` // on-demand / spot
	NodeError      string            `json:"nodeError,omitempty"`    // node unreadable (gone, or no RBAC)
	PodIP          string            `json:"podIP,omitempty"`
	PodIPs         []string          `json:"podIPs,omitempty"`
	HostIP         string            `json:"hostIP,omitempty"`
	ServiceAccount string            `json:"serviceAccount"`
	QoSClass       string            `json:"qosClass,omitempty"`
	PriorityClass  string            `json:"priorityClass,omitempty"`
	Priority       *int32            `json:"priority,omitempty"`
	RestartPolicy  string            `json:"restartPolicy,omitempty"`
	Conditions     []PodCondition    `json:"conditions"`
	NodeSelector   map[string]string `json:"nodeSelector,omitempty"`
	Tolerations    []string          `json:"tolerations"`
	Affinity       []string          `json:"affinity,omitempty"`
	Volumes        []VolumeGroup     `json:"volumes"`
	Containers     []ContainerBrief  `json:"containers"`
	InitContainers []ContainerBrief  `json:"initContainers,omitempty"`
}

// PodRef points at another object the page can open (kind is the list id: "replicasets.apps").
type PodRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type PodCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// VolumeGroup is one volume type (Persistent Volume Claim, ConfigMap, Secret, ...) and its volumes.
type VolumeGroup struct {
	Type    string      `json:"type"`
	Volumes []VolumeRef `json:"volumes"`
}

type VolumeRef struct {
	Name   string  `json:"name"`
	Source string  `json:"source,omitempty"` // claim / configmap / secret name, path, medium...
	Link   *PodRef `json:"link,omitempty"`   // something the page can open
}

type ContainerBrief struct {
	Name     string `json:"name"`
	Image    string `json:"image"`
	Ready    bool   `json:"ready"`
	Restarts int32  `json:"restarts"`
	State    string `json:"state"`
}

// Node labels that name the pool a node belongs to, most specific first.
var poolLabels = []string{
	"karpenter.sh/nodepool",
	"eks.amazonaws.com/nodegroup",
	"alpha.eksctl.io/nodegroup-name",
	"cloud.google.com/gke-nodepool",
	"kubernetes.azure.com/agentpool",
	"nodepool",
}

// workload kinds a controller reference can name, as list ids the page understands.
var ownerListID = map[string]string{
	"ReplicaSet": "replicasets.apps", "StatefulSet": "statefulsets.apps", "DaemonSet": "daemonsets.apps",
	"Job": "jobs.batch", "Deployment": "deployments.apps", "CronJob": "cronjobs.batch", "Node": "nodes",
	"ReplicationController": "replicationcontrollers",
}

func (c *Cluster) PodDetails(ctx context.Context, namespace, name string) (*PodDetails, error) {
	pod, err := c.Typed.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	d := podDetailsFrom(pod)
	if pod.Spec.NodeName != "" {
		node, err := c.Typed.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
		if err != nil {
			d.NodeError = err.Error()
		} else {
			d.addNode(node)
		}
	}
	return d, nil
}

func podDetailsFrom(p *corev1.Pod) *PodDetails {
	d := &PodDetails{
		Name: p.Name, Namespace: p.Namespace, Created: p.CreationTimestamp.Time,
		Labels: p.Labels, Annotations: len(p.Annotations),
		Phase: string(p.Status.Phase), Reason: p.Status.Reason,
		Node: p.Spec.NodeName, PodIP: p.Status.PodIP, HostIP: p.Status.HostIP,
		ServiceAccount: p.Spec.ServiceAccountName, QoSClass: string(p.Status.QOSClass),
		PriorityClass: p.Spec.PriorityClassName, Priority: p.Spec.Priority,
		RestartPolicy: string(p.Spec.RestartPolicy), NodeSelector: p.Spec.NodeSelector,
		Conditions: []PodCondition{}, Tolerations: []string{}, Volumes: []VolumeGroup{}, Containers: []ContainerBrief{},
	}
	if d.Labels == nil {
		d.Labels = map[string]string{}
	}
	if d.ServiceAccount == "" {
		d.ServiceAccount = "default"
	}
	if p.DeletionTimestamp != nil {
		d.Phase = "Terminating"
	}
	for _, ip := range p.Status.PodIPs {
		d.PodIPs = append(d.PodIPs, ip.IP)
	}
	for _, o := range p.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			id := ownerListID[o.Kind]
			if id == "" {
				id = strings.ToLower(o.Kind) + "s"
			}
			d.ControlledBy = &PodRef{Kind: id, Name: o.Name}
			break
		}
	}
	for _, c := range p.Status.Conditions {
		d.Conditions = append(d.Conditions, PodCondition{Type: string(c.Type), Status: string(c.Status), Reason: c.Reason, Message: c.Message})
	}
	for _, t := range p.Spec.Tolerations {
		d.Tolerations = append(d.Tolerations, tolerationText(t))
	}
	d.Affinity = affinityText(p.Spec.Affinity)
	d.Volumes = volumeGroups(p.Spec.Volumes)
	d.Containers = containerBriefs(p.Spec.Containers, p.Status.ContainerStatuses)
	if len(p.Spec.InitContainers) > 0 {
		d.InitContainers = containerBriefs(p.Spec.InitContainers, p.Status.InitContainerStatuses)
	}
	d.Health = podDetailsHealth(d)
	return d
}

func (d *PodDetails) addNode(n *corev1.Node) {
	l := n.Labels
	for _, k := range poolLabels {
		if v := l[k]; v != "" {
			d.NodePool, d.NodePoolSource = v, k
			break
		}
	}
	if d.NodePool == "" && (l["eks.amazonaws.com/compute-type"] == "fargate" || strings.HasPrefix(n.Name, "fargate-")) {
		d.NodePool, d.NodePoolSource = "fargate", "eks.amazonaws.com/compute-type"
	}
	d.InstanceType = first(l["node.kubernetes.io/instance-type"], l["beta.kubernetes.io/instance-type"])
	d.Zone = first(l["topology.kubernetes.io/zone"], l["failure-domain.beta.kubernetes.io/zone"])
	d.CapacityType = first(l["karpenter.sh/capacity-type"], strings.ToLower(l["eks.amazonaws.com/capacityType"]))
	d.CapacityType = strings.ReplaceAll(d.CapacityType, "_", "-")
}

func first(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func podDetailsHealth(d *PodDetails) Health {
	switch d.Phase {
	case "Failed":
		return Failing
	case "Pending", "Unknown", "Terminating":
		return Warning
	case "Succeeded":
		return Healthy
	}
	for _, c := range d.Containers {
		if !c.Ready {
			return Warning
		}
	}
	return Healthy
}

func tolerationText(t corev1.Toleration) string {
	s := t.Key
	switch {
	case t.Operator == corev1.TolerationOpExists && s == "":
		s = "everything (Exists)"
	case t.Operator == corev1.TolerationOpExists:
		s += " (Exists)"
	default:
		s += "=" + t.Value
	}
	if t.Effect != "" {
		s += ":" + string(t.Effect)
	}
	if t.TolerationSeconds != nil {
		s += fmt.Sprintf(" for %ds", *t.TolerationSeconds)
	}
	return s
}

// affinityText summarises affinity the way it is read: required node terms, and which
// pods it keeps apart from or close to (by label selector and topology).
func affinityText(a *corev1.Affinity) []string {
	if a == nil {
		return nil
	}
	var out []string
	if na := a.NodeAffinity; na != nil && na.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		for _, t := range na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
			var parts []string
			for _, e := range t.MatchExpressions {
				parts = append(parts, fmt.Sprintf("%s %s %s", e.Key, e.Operator, strings.Join(e.Values, ",")))
			}
			if len(parts) > 0 {
				out = append(out, "node must have: "+strings.Join(parts, " and "))
			}
		}
	}
	terms := func(prefix string, ts []corev1.PodAffinityTerm) {
		for _, t := range ts {
			sel := "any pod"
			if t.LabelSelector != nil && len(t.LabelSelector.MatchLabels) > 0 {
				var kv []string
				for k, v := range t.LabelSelector.MatchLabels {
					kv = append(kv, k+"="+v)
				}
				sort.Strings(kv)
				sel = strings.Join(kv, ",")
			}
			out = append(out, fmt.Sprintf("%s %s (per %s)", prefix, sel, t.TopologyKey))
		}
	}
	if pa := a.PodAntiAffinity; pa != nil {
		terms("not with", pa.RequiredDuringSchedulingIgnoredDuringExecution)
	}
	if pa := a.PodAffinity; pa != nil {
		terms("together with", pa.RequiredDuringSchedulingIgnoredDuringExecution)
	}
	return out
}

func volumeGroups(vs []corev1.Volume) []VolumeGroup {
	groups := map[string][]VolumeRef{}
	add := func(typ string, v VolumeRef) { groups[typ] = append(groups[typ], v) }
	for _, v := range vs {
		s := v.VolumeSource
		switch {
		case s.PersistentVolumeClaim != nil:
			add("Persistent Volume Claim", VolumeRef{Name: v.Name, Source: s.PersistentVolumeClaim.ClaimName,
				Link: &PodRef{Kind: "persistentvolumeclaims", Name: s.PersistentVolumeClaim.ClaimName}})
		case s.Ephemeral != nil:
			add("Ephemeral (generic)", VolumeRef{Name: v.Name, Source: "claim created per pod"})
		case s.ConfigMap != nil:
			add("ConfigMap", VolumeRef{Name: v.Name, Source: s.ConfigMap.Name, Link: &PodRef{Kind: "configmaps", Name: s.ConfigMap.Name}})
		case s.Secret != nil:
			add("Secret", VolumeRef{Name: v.Name, Source: s.Secret.SecretName, Link: &PodRef{Kind: "secrets", Name: s.Secret.SecretName}})
		case s.Projected != nil:
			var parts []string
			for _, p := range s.Projected.Sources {
				switch {
				case p.ServiceAccountToken != nil:
					parts = append(parts, "service account token")
				case p.ConfigMap != nil:
					parts = append(parts, "configmap "+p.ConfigMap.Name)
				case p.Secret != nil:
					parts = append(parts, "secret "+p.Secret.Name)
				case p.DownwardAPI != nil:
					parts = append(parts, "downward API")
				}
			}
			add("Projected", VolumeRef{Name: v.Name, Source: strings.Join(parts, ", ")})
		case s.EmptyDir != nil:
			src := "node disk"
			if s.EmptyDir.Medium == corev1.StorageMediumMemory {
				src = "memory"
			}
			if s.EmptyDir.SizeLimit != nil {
				src += ", limit " + s.EmptyDir.SizeLimit.String()
			}
			add("Empty Dir", VolumeRef{Name: v.Name, Source: src})
		case s.HostPath != nil:
			add("Host Path", VolumeRef{Name: v.Name, Source: s.HostPath.Path})
		case s.DownwardAPI != nil:
			add("Downward API", VolumeRef{Name: v.Name})
		case s.CSI != nil:
			add("CSI", VolumeRef{Name: v.Name, Source: s.CSI.Driver})
		case s.NFS != nil:
			add("NFS", VolumeRef{Name: v.Name, Source: s.NFS.Server + ":" + s.NFS.Path})
		default:
			add("Other", VolumeRef{Name: v.Name})
		}
	}
	order := []string{"Persistent Volume Claim", "Ephemeral (generic)", "ConfigMap", "Secret", "Projected", "Empty Dir", "Host Path", "Downward API", "CSI", "NFS", "Other"}
	out := []VolumeGroup{}
	for _, t := range order {
		if g := groups[t]; len(g) > 0 {
			out = append(out, VolumeGroup{Type: t, Volumes: g})
		}
	}
	return out
}

func containerBriefs(spec []corev1.Container, st []corev1.ContainerStatus) []ContainerBrief {
	byName := map[string]corev1.ContainerStatus{}
	for _, s := range st {
		byName[s.Name] = s
	}
	out := []ContainerBrief{}
	for _, c := range spec {
		b := ContainerBrief{Name: c.Name, Image: c.Image, State: "waiting"}
		if s, ok := byName[c.Name]; ok {
			b.Ready, b.Restarts = s.Ready, s.RestartCount
			switch {
			case s.State.Running != nil:
				b.State = "running"
			case s.State.Terminated != nil:
				b.State = "terminated: " + first(s.State.Terminated.Reason, fmt.Sprintf("exit %d", s.State.Terminated.ExitCode))
			case s.State.Waiting != nil:
				b.State = "waiting: " + first(s.State.Waiting.Reason, "pending")
			}
		}
		out = append(out, b)
	}
	return out
}
