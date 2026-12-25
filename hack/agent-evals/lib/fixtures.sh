pr_remote() {
  git init -q --bare -b main "$EVAL_STATE/remote.git"
  git remote add origin "$EVAL_STATE/remote.git"
  git push -q origin main
  git checkout -q -b "$1"
}

pr_publish() {
  git push -q -u origin HEAD
  git remote set-url origin /run/eval/state/remote.git
  jq --arg head "$(git rev-parse HEAD)" '.pr.headRefOid = $head' "$1" >"$EVAL_STATE/github.json"
}

commit() {
  git add -A
  git commit -qs -m "$1"
}
