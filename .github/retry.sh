# Runs a command up to four times: a registry now and then refuses one upload.
retry() {
  local try
  for try in 1 2 3; do
    "$@" && return 0
    echo "try $try failed, again in $((try * 15)) s: $1 $2" >&2
    sleep $((try * 15))
  done
  "$@"
}
