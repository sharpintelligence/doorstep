#!/usr/bin/env bash
set -euo pipefail

package="${PACKAGE:?PACKAGE is required}"
owner="${OWNER:?OWNER is required}"
keep="${KEEP:-20}"
days="${DAYS:-90}"
dry_run="${DRY_RUN:-true}"
if [[ "$dry_run" != "false" ]]; then
  dry_run=true
fi

owner_type=$(gh api "users/${owner}" --jq .type)
if [[ "$owner_type" == "Organization" ]]; then
  base="orgs/${owner}"
else
  base="users/${owner}"
fi

versions=$(gh api --paginate "${base}/packages/container/${package}/versions?per_page=100" --jq '.[]' | jq -s '.')

doomed=$(jq -r --argjson days "$days" --argjson keep "$keep" '
  [ .[]
    | select((.metadata.container.tags | length) > 0)
    | select(all(.metadata.container.tags[]; test("^[0-9a-f]{40}$"))) ]
  | sort_by(.created_at) | reverse
  | .[$keep:]
  | map(select((.created_at | fromdateiso8601) < (now - $days * 86400)))
  | .[] | "\(.id) \(.created_at) \(.metadata.container.tags | join(","))"
' <<<"$versions")

if [[ -z "$doomed" ]]; then
  echo "nothing to delete"
  exit 0
fi

failed=0
while read -r id created tags; do
  if [[ "$dry_run" == "true" ]]; then
    echo "would delete version ${id} (${tags}, created ${created})"
  else
    echo "deleting version ${id} (${tags}, created ${created})"
    if ! gh api -X DELETE "${base}/packages/container/${package}/versions/${id}"; then
      echo "failed to delete version ${id}" >&2
      failed=1
    fi
  fi
done <<<"$doomed"

exit "$failed"
