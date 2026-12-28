#!/usr/bin/env bash
# 把新构建的镜像 tag 回写到 cloudops-gitops 的 values/<service>.yaml。
#
# 为什么不直接 patch 集群里的 Argo Application：
#   Application 自身也由 cloudops-gitops 托管，dev 环境开了 selfHeal。
#   只在运行时 PATCH spec.source.helm.parameters 会被 selfHeal 立刻改回 Git 里的旧 tag，
#   表现为「CI 构建成功但 Pod 一直是旧镜像」，且每次发版都要人工改两处。
#   让 Git 成为唯一事实来源后，selfHeal 变成保障而不是阻碍。
#
# 认证：优先 SSH（agent Pod 挂了 jenkins-gitops-ssh secret 到 ~/.ssh），
#      其次 HTTPS + GH_USER/GH_TOKEN。
set -euo pipefail

SVC="${GITOPS_SVC:?必须设置 GITOPS_SVC}"
TAG="${GITOPS_TAG:?必须设置 GITOPS_TAG}"
BRANCH="${GITOPS_BRANCH:-main}"

GH_SSH_REPO="git@github.com:jianggan20240209/cloudops-gitops.git"
GH_HTTPS_REPO="https://github.com/jianggan20240209/cloudops-gitops.git"

# 选择远端：SSH key 可用则优先
SSH_DIR="${HOME:-/home/jenkins}/.ssh"
if [ -n "${GITOPS_REPO:-}" ]; then
  REPO_URL="${GITOPS_REPO}"
elif [ -r "${SSH_DIR}/id_rsa" ]; then
  REPO_URL="${GH_SSH_REPO}"
  export GIT_SSH_COMMAND="ssh -i ${SSH_DIR}/id_rsa -o UserKnownHostsFile=${SSH_DIR}/known_hosts -o StrictHostKeyChecking=yes"
else
  GH_USER="${GH_USER:?无 SSH key 时必须提供 GH_USER}"
  GH_TOKEN="${GH_TOKEN:?无 SSH key 时必须提供 GH_TOKEN}"
  REPO_URL="https://${GH_USER}:${GH_TOKEN}@github.com/jianggan20240209/cloudops-gitops.git"
fi
echo "[writeback] SSH key 检查: ${SSH_DIR}/id_rsa readable=$([ -r "${SSH_DIR}/id_rsa" ] && echo yes || echo no)"
echo "[writeback] 使用远端 ${REPO_URL%%@*}@..."

CANDIDATES="
dev/backend/deployment/go/base/values/${SVC}.yaml
dev/frontend/deployment/ui/base/values/${SVC}.yaml
"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

cd "${WORK}"
git init -q .
git remote add origin "${REPO_URL}"
git config user.email "jenkins@jianggan.cn"
git config user.name "jenkins-ci"

GIT_NET_OPTS="-c http.version=HTTP/1.1 -c http.lowSpeedLimit=0 -c http.lowSpeedTime=999999"

git ${GIT_NET_OPTS} fetch -q --depth 1 origin "${BRANCH}" 2>/dev/null \
  || { echo "[writeback] fetch 失败"; exit 1; }
git checkout -q -B "${BRANCH}" FETCH_HEAD

VALUES_PATH=""
for cand in ${CANDIDATES}; do
  if [ -f "${cand}" ]; then VALUES_PATH="${cand}"; break; fi
done

if [ -z "${VALUES_PATH}" ]; then
  echo "[writeback] 未在 backend/frontend 下找到 ${SVC}.yaml，跳过"
  exit 0
fi

OLD="$(grep -E '^  imageTag:' "${VALUES_PATH}" | sed 's/.*imageTag: *//' | tr -d '\r')"
echo "[writeback] ${SVC}: ${OLD:-<empty>} -> ${TAG}"

if [ "${OLD}" = "${TAG}" ]; then
  echo "[writeback] 已是目标 tag，无需提交"
  exit 0
fi

sed -i "s/^  imageTag: .*/  imageTag: ${TAG}/" "${VALUES_PATH}"
git add "${VALUES_PATH}"
git commit --trailer "Co-authored-by: Grok Build <cursoragent@cursor.com>" -q -m "chore(gitops): ${SVC} imageTag ${OLD:-<empty>} -> ${TAG} [skip ci]"

for i in 1 2 3; do
  PUSH_LOG="$(mktemp)"
  if git ${GIT_NET_OPTS} push -q origin "HEAD:${BRANCH}" 2>"${PUSH_LOG}"; then
    echo "[writeback] 已回写并推送 ${SVC}=${TAG}（第 ${i} 次尝试成功）"
    rm -f "${PUSH_LOG}"
    exit 0
  fi
  echo "[writeback] 推送失败（第 ${i} 次）："
  sed -e 's/[A-Za-z0-9_-]\{24,\}/<redacted>/g' "${PUSH_LOG}" | head -5
  rm -f "${PUSH_LOG}"
  sleep 5
done

echo "[writeback] 推送三次均失败，请检查网络 / 凭证权限" >&2
exit 1
