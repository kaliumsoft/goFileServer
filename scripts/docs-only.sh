#!/usr/bin/env bash
set -euo pipefail

# Prints docs_only=true when the commit under test changes only docs/ and Markdown files in the root folder.
# CI sets EVENT and, for a push, BEFORE. Any doubt prints docs_only=false, so the tests run.
result=false
base=
case ${EVENT:-} in
    pull_request) base=HEAD^1 ;; # CI checks out the merge commit; its first parent is the target branch
    push) git fetch -q --depth=1 origin "${BEFORE:-}" >&2 && base=$BEFORE ;;
esac
# --no-renames lists both names of a moved file, so moving code into docs/ still runs the tests.
if [[ -n $base ]] && files=$(git -c core.quotePath=false diff --name-only --no-renames "$base" HEAD) && [[ -n $files ]]; then
    printf 'Changed files:\n%s\n' "$files" >&2
    grep -qvE '^(docs/.*|[^/]+\.md)$' <<< "$files" || result=true
fi
echo "docs_only=$result"
