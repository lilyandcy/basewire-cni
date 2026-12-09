#!/usr/bin/env bash
set -euo pipefail

mkdir -p /var/lib/basewire /run/basewire /etc/cni/net.d /var/log
exec /usr/local/bin/basewire-agent \
  --cluster-cidr=auto \
  --node-cidr-file=/etc/basewire/node-cidr.json \
  --kubeconfig=/etc/basewire/kubeconfig,/etc/kubernetes/kubelet.conf,/var/lib/kubelet/kubeconfig \
  --conflist-path=/etc/cni/net.d/10-basewire.conflist \
  --data-dir=/var/lib/basewire \
  --metrics-log=/var/log/basewire-cni.log \
  --metrics-log-max-bytes=10485760 \
  --ready-file=/run/basewire/agent-ready.json \
  --vxlan-iface=vxlan0 \
  --vxlan-id=4096 \
  --vxlan-port=8472 \
  --enable-network-policy=true \
  --metrics-addr=127.0.0.1:9490
