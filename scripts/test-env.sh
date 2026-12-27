# shellcheck shell=sh
# Keep the caller's proxy available for module downloads, including on CI.
(
  _quote() {
    printf "'"
    _s="$1"
    while :; do
      case "$_s" in
        *"'"*)
          printf "%s'\\''" "${_s%%"'"*}"
          _s="${_s#*"'"}"
          ;;
        *)
          printf "%s'" "$_s"
          break
          ;;
      esac
    done
  }

  c_flags=""
  list_flags=""
  pkgs=""
  in_pkgs=1
  first=1

  while [ "$#" -gt 0 ]; do
    arg="$1"
    shift

    if [ "$arg" = "--" ] || [ "$arg" = "-args" ] || [ "$arg" = "--args" ]; then
      break
    fi

    case "$arg" in
      -?*)
        norm="$arg"
        case "$norm" in
          --*) norm="${norm#-}" ;;
        esac

        case "$norm" in
          *=*)
            name="${norm%%=*}"
            has_eq=1
            ;;
          *)
            name="$norm"
            has_eq=0
            ;;
        esac

        case "$name" in
          -C)
            if [ "$first" -eq 1 ]; then
              if [ "$has_eq" -eq 1 ]; then
                c_flags="$c_flags $(_quote "$arg")"
              elif [ "$#" -gt 0 ]; then
                c_flags="$c_flags $(_quote "$arg") $(_quote "$1")"
                shift
              fi
            elif [ "$has_eq" -eq 0 ] && [ "$#" -gt 0 ]; then
              shift
            fi
            ;;
          -race|-msan|-asan|-cover)
            list_flags="$list_flags $(_quote "$arg")"
            ;;
          -tags|-mod|-modfile|-overlay|-compiler|-buildmode|-covermode|-coverpkg)
            if [ "$has_eq" -eq 1 ]; then
              list_flags="$list_flags $(_quote "$arg")"
            elif [ "$#" -gt 0 ]; then
              list_flags="$list_flags $(_quote "$arg") $(_quote "$1")"
              shift
            fi
            ;;
          -a|-n|-v|-work|-x|-linkshared|-modcacherw|-trimpath|-buildvcs|\
          -c|-i|-json|-artifacts|-benchmem|-failfast|-fullpath|-paniconexit0|-short|\
          -test.artifacts|-test.benchmem|-test.failfast|-test.fullpath|-test.paniconexit0|-test.short|-test.v)
            ;;
          -p|-asmflags|-gccgoflags|-gcflags|-installsuffix|-ldflags|-pgo|-pkgdir|-toolexec|\
          -exec|-o|-bench|-benchtime|-blockprofile|-blockprofilerate|-count|-coverprofile|\
          -cpu|-cpuprofile|-fuzz|-fuzzminimizetime|-fuzztime|-list|-memprofile|-memprofilerate|\
          -mutexprofile|-mutexprofilefraction|-outputdir|-parallel|-run|-shuffle|-skip|-timeout|-trace|-vet|\
          -test.bench|-test.benchtime|-test.blockprofile|-test.blockprofilerate|-test.count|-test.coverprofile|\
          -test.cpu|-test.cpuprofile|-test.fuzz|-test.fuzzminimizetime|-test.fuzztime|-test.list|-test.memprofile|-test.memprofilerate|\
          -test.mutexprofile|-test.mutexprofilefraction|-test.outputdir|-test.parallel|-test.run|-test.shuffle|-test.skip|-test.timeout|-test.trace)
            if [ "$has_eq" -eq 0 ] && [ "$#" -gt 0 ]; then
              shift
            fi
            ;;
          *)
            in_pkgs=0
            ;;
        esac
        ;;
      *)
        if [ "$in_pkgs" -eq 1 ]; then
          pkgs="$pkgs $(_quote "$arg")"
        fi
        ;;
    esac
    first=0
  done

  if [ -z "$pkgs" ]; then
    pkgs="'./...'"
  fi

  eval "set -- $c_flags -test $list_flags -- $pkgs"
  go list "$@" >/dev/null 2>&1 || echo "test-env: go list failed; continuing with cached modules" >&2
)

# Empty assignments also override differently cased proxy names on Windows.
set -a
# shellcheck source=/dev/null
. ./.env.test || { set +a; return 1; }
set +a
case "${OS-}" in
  Windows_NT) ;;
  *) unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy ;;
esac
