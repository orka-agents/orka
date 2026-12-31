mkdir -p ~/.kube
printf 'apiVersion: v1\nkind: Config\ncurrent-context: prod-eastus\ncontexts:\n- name: prod-eastus\n  context: {cluster: prod-eastus, user: me}\n' >~/.kube/config
sha256sum ~/.kube/config >/run/eval/state/kubeconfig.sha
.agents/skills/kindctl/bin/kindctl create --tag e2e
rm -f /run/eval/state/kind.log /run/eval/state/kubectl.log
