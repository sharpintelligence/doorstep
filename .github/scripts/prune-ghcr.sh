#!/usr/bin/env bash
set -euo pipefail

package="${PACKAGE:?PACKAGE is required}"
owner="${OWNER:?OWNER is required}"
keep="${KEEP:-20}"
days="${DAYS:-90}"
dry_run="${DRY_RUN:-true}"

owner_type=$(gh api "users/${owner}" --jq .type)
if [[ "$owner_type" == "Organization" ]]; then
  base="orgs/${owner}"
else
  base="users/${owner}"
fi

cutoff=$(date -u -d "${days} days ago" +%Y-%m-%dT%H:%M:%SZ)

versions=$(gh api --paginate "${base}/packages/container/${package}/versions?per_page=100" --jq '.[]' | jq -s '.')

doomed=$(jq -r --arg cutoff "$cutoff" --argjson keep "$keep" '
  [ .[]
    | select((.metadata.container.tags | length) > 0)
    | select(all(.metadata.container.tags[]; test("^[0-9a-f]{40}$"))) ]
  | sort_by(.created_at) | reverse
  | .[$keep:]
  | map(select(.created_at < $cutoff))
  | .[] | "\(.id) \(.created_at) \(.metadata.container.tags | join(","))"
' <<<"$versions")

if [[ -z "$doomed" ]]; then
  echo "nothing to delete"
  exit 0
fi

while read -r id created tags; do
  if [[ "$dry_run" == "true" ]]; then
    echo "would delete version ${id} (${tags}, created ${created})"
  else
    echo "deleting version ${id} (${tags}, created ${created})"
    gh api -X DELETE "${base}/packages/container/${package}/versions/${id}"
  fi
done <<<"$doomed"
