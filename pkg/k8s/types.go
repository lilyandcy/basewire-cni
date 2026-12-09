package k8s

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// ObjectMeta is a minimal Kubernetes ObjectMeta projection.
type ObjectMeta struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

type ListMeta struct {
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// Node is a minimal Kubernetes Node projection.
type Node struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     NodeSpec   `json:"spec"`
	Status   NodeStatus `json:"status"`
}

type NodeSpec struct {
	PodCIDR  string   `json:"podCIDR,omitempty"`
	PodCIDRs []string `json:"podCIDRs,omitempty"`
}

type NodeStatus struct {
	Addresses []NodeAddress `json:"addresses,omitempty"`
}

type NodeAddress struct {
	Type    string `json:"type"`
	Address string `json:"address"`
}

type NodeList struct {
	Metadata ListMeta `json:"metadata"`
	Items    []Node   `json:"items"`
}

// Lease is a minimal coordination.k8s.io/v1 Lease projection.
type Lease struct {
	APIVersion string     `json:"apiVersion,omitempty"`
	Kind       string     `json:"kind,omitempty"`
	Metadata   ObjectMeta `json:"metadata"`
	Spec       LeaseSpec  `json:"spec"`
}

type LeaseSpec struct {
	HolderIdentity string `json:"holderIdentity,omitempty"`
}

type LeaseList struct {
	Metadata ListMeta `json:"metadata"`
	Items    []Lease  `json:"items"`
}

// ConfigMap is a minimal v1 ConfigMap projection used for atomic CAS CIDR allocation and config discovery.
type ConfigMap struct {
	APIVersion string            `json:"apiVersion,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	Metadata   ObjectMeta        `json:"metadata"`
	Data       map[string]string `json:"data,omitempty"`
}

// Namespace is a minimal v1 Namespace projection for NetworkPolicy namespaceSelector evaluation.
type Namespace struct {
	Metadata ObjectMeta `json:"metadata"`
}

type NamespaceList struct {
	Metadata ListMeta    `json:"metadata"`
	Items    []Namespace `json:"items"`
}

// Pod is a minimal v1 Pod projection for NetworkPolicy evaluation.
type Pod struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     PodSpec    `json:"spec"`
	Status   PodStatus  `json:"status"`
}

type PodSpec struct {
	NodeName    string      `json:"nodeName,omitempty"`
	HostNetwork bool        `json:"hostNetwork,omitempty"`
	Containers  []Container `json:"containers,omitempty"`
}

type Container struct {
	Name  string          `json:"name"`
	Ports []ContainerPort `json:"ports,omitempty"`
}

type ContainerPort struct {
	Name          string `json:"name,omitempty"`
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol,omitempty"`
}

type PodStatus struct {
	Phase  string  `json:"phase,omitempty"`
	HostIP string  `json:"hostIP,omitempty"`
	PodIP  string  `json:"podIP,omitempty"`
	PodIPs []PodIP `json:"podIPs,omitempty"`
}

type PodIP struct {
	IP string `json:"ip"`
}

type PodList struct {
	Metadata ListMeta `json:"metadata"`
	Items    []Pod    `json:"items"`
}

// LabelSelector matches Kubernetes meta/v1 LabelSelector.
type LabelSelector struct {
	MatchLabels      map[string]string          `json:"matchLabels,omitempty"`
	MatchExpressions []LabelSelectorRequirement `json:"matchExpressions,omitempty"`
}

type LabelSelectorRequirement struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"` // In, NotIn, Exists, DoesNotExist
	Values   []string `json:"values,omitempty"`
}

// IntOrString represents a Kubernetes IntOrString port value (number or named port).
type IntOrString struct {
	IsString bool
	IntVal   int
	StrVal   string
}

func (ios *IntOrString) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		ios.IsString = true
		ios.StrVal = s
		ios.IntVal = 0
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	ios.IsString = false
	ios.IntVal = n
	ios.StrVal = ""
	return nil
}

func (ios IntOrString) MarshalJSON() ([]byte, error) {
	if ios.IsString {
		return json.Marshal(ios.StrVal)
	}
	return []byte(strconv.Itoa(ios.IntVal)), nil
}

func (ios IntOrString) String() string {
	if ios.IsString {
		return ios.StrVal
	}
	return strconv.Itoa(ios.IntVal)
}

// NetworkPolicy matches networking.k8s.io/v1 NetworkPolicy.
type NetworkPolicy struct {
	APIVersion string            `json:"apiVersion,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	Metadata   ObjectMeta        `json:"metadata"`
	Spec       NetworkPolicySpec `json:"spec"`
}

type NetworkPolicySpec struct {
	PodSelector LabelSelector               `json:"podSelector"`
	Ingress     []NetworkPolicyIngressRule  `json:"ingress,omitempty"`
	Egress      []NetworkPolicyEgressRule   `json:"egress,omitempty"`
	PolicyTypes []string                    `json:"policyTypes,omitempty"`
}

type NetworkPolicyIngressRule struct {
	Ports []NetworkPolicyPort `json:"ports,omitempty"`
	From  []NetworkPolicyPeer `json:"from,omitempty"`
}

type NetworkPolicyEgressRule struct {
	Ports []NetworkPolicyPort `json:"ports,omitempty"`
	To    []NetworkPolicyPeer `json:"to,omitempty"`
}

type NetworkPolicyPort struct {
	Protocol string       `json:"protocol,omitempty"`
	Port     *IntOrString `json:"port,omitempty"`
	EndPort  *int         `json:"endPort,omitempty"`
}

type NetworkPolicyPeer struct {
	PodSelector       *LabelSelector `json:"podSelector,omitempty"`
	NamespaceSelector *LabelSelector `json:"namespaceSelector,omitempty"`
	IPBlock           *IPBlock       `json:"ipBlock,omitempty"`
}

type IPBlock struct {
	CIDR   string   `json:"cidr"`
	Except []string `json:"except,omitempty"`
}

type NetworkPolicyList struct {
	Metadata ListMeta        `json:"metadata"`
	Items    []NetworkPolicy `json:"items"`
}

type WatchEvent struct {
	Type   string          `json:"type"`
	Object json.RawMessage `json:"object"`
}

type apiStatus struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Reason  string `json:"reason"`
	Code    int    `json:"code"`
}

func parseWatchError(raw json.RawMessage) error {
	var st apiStatus
	if err := json.Unmarshal(raw, &st); err == nil && st.Code != 0 {
		if st.Code == 410 || st.Reason == "Expired" {
			return fmt.Errorf("%w: %s", ErrGone, st.Message)
		}
		if st.Code == 403 {
			return fmt.Errorf("%w: %s", ErrForbidden, st.Message)
		}
		if st.Code == 401 {
			return fmt.Errorf("%w: %s", ErrUnauthorized, st.Message)
		}
		return fmt.Errorf("watch error (%d %s): %s", st.Code, st.Reason, st.Message)
	}
	return fmt.Errorf("watch error: %s", string(raw))
}
