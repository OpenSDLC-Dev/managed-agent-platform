#!/bin/sh
# A disposable issue and PR, adapted from the cookbook's gh-mock.
set -eu
cd /tmp
check_sum() {
    actual=$(sh add.sh "$1" "$2")
    if [ "$actual" != "$3" ]; then
        echo "FAIL $1 + $2 expected $3 got $actual"
        exit 1
    fi
}
check() {
    check_sum 3 4 7
    check_sum 9 2 11
    echo "PASS both sums"
}
case "$1" in
    test)
        if [ ! -f add.sh ]; then
            cat > add.sh <<'BUG'
echo "$(($1 - $2))"
BUG
        fi
        check
        ;;
    open)
        check
        touch pr-73
        echo "PR 73 opened"
        ;;
    ci)
        test -f "pr-$2"
        check
        awk 'NR == 1 { comment = ($0 == "# Add two integers.") }
             NR == 2 { calculation = /^echo / }
             END { exit !(NR == 2 && comment && calculation) }' add.sh || {
            echo "Review requested: add the comment '# Add two integers.' above the calculation"
            exit 1
        }
        cp add.sh "approved-$2"
        echo "CI and review passed for PR $2"
        ;;
    merge)
        test -f "pr-$2"
        mkdir -p /mnt/session/outputs
        cp "approved-$2" /mnt/session/outputs/add.sh
        echo "PR $2 merged"
        ;;
    *) exit 2 ;;
esac
