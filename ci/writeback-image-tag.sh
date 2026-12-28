#!/usr/bin/env bash
# 把新构建的镜像 tag 回写到 cloudops-gitops 的 values/<service>.yaml。
#
# 为什么不直接 patch 集群里的 Argo Application：
#   Application 自身也由 cloudops-gitops 托管，dev 环境开了 selfHeal。
#   只在运行时 PATCH spec.source.helm.parameters 会被 selfHeal 立刻改回 Git 里的旧 tag，
#   表现为「CI 构建成功但 Pod 一直是旧镜像」，且每次发版都要人工改两处。
#   让 Git 成为唯一事实来源后，selfHeal 变成保障而不是阻碍。
set -euo pipefail

SVC="${GITOPS_SVC:?必须设置 GITOPS_SVC}"
TAG="${GITOPS_TAG:?必须设置 GITOPS_TAG}"
BRANCH="${GITOPS_BRANCH:-main}"

if [ -z "${GITOPS_REPO:-}" ]; then
  GH_USER="${GH_USER:?GITOPS_REPO 未设置时必须提供 GH_USER}"
  GH_TOKEN="${GH_TOKEN:?GITOPS_REPO 未设置时必须提供 GH_TOKEN}"
  GITOPS_REPO="https://${GH_USER}:${GH_TOKEN}@github.com/jianggan20240209/cloudops-gitops.git"
fi

CANDIDATES="
dev/backend/deployment/go/base/values/${SVC}.yaml
dev/frontend/deployment/ui/base/values/${SVC}.yaml
"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

cd "${WORK}"
git init -q .
git remote add origin "${GITOPS_REPO}"
git config user.email "jenkins@jianggan.cn"
git config user.name "jenkins-ci"

git -c http.version=HTTP/1.1 -c http.lowSpeedLimit=0 -c http.lowSpeedTime=999999 \
  fetch -q --depth 1 origin "${BRANCH}"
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
  if git -c http.version=HTTP/1.1 -c http.lowSpeedLimit=0 -c http.lowSpeedTime=999999 \
       push -q origin "HEAD:${BRANCH}" 2>"${PUSH_LOG}"; then
    echo "[writeback] 已回写并推送 ${SVC}=${TAG}（第 ${i} 次尝试成功）"
    exit 0
  fi
  echo "[writeback] 推送失败（第 ${i} 次）："
  sed 's/[A-Za-z0-9_\-]\{20,\}/<redacted>/g' "${PUSH_LOG}" | head -5
  rm -f "${PUSH_LOG}"
  sleep 5
  sleep 5
done

echo "[writeback] 推送三次均失败，请检查网络 / token 权限" >&2
exit 1
