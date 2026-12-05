#!/usr/bin/env bash
# Source this file, then call arm_env stock or arm_env spec.
_arm_bench_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)" || return

arm_env() {
  case "${1:-}" in
    stock)
      export ARM_D=4 ARM_SRC="$HOME/code/spec/stock" ARM_PROGRAM=project-build-stock ARM_SPEC=0
      ;;
    spec)
      export ARM_D=5 ARM_SRC="$HOME/code/spec/temporal" ARM_PROGRAM=project-build-speculative ARM_SPEC=1
      ;;
    *) printf 'unknown benchmark arm: %s\n' "${1:-}" >&2; return 2 ;;
  esac

  export DYNCFG="$_arm_bench_dir/dynamicconfig.spec.yaml"
  export ARM_FRONTEND="127.0.0.1:7${ARM_D}33" ARM_METRICS="http://127.0.0.1:8${ARM_D}00/metrics"
  export ARM_PG_PORT="543${ARM_D}" ARM_PROJECT="tp-$1" ARM_PROM_BASE="9${ARM_D}91"
  export ARM_PROCSTAT="9${ARM_D}95"
}
