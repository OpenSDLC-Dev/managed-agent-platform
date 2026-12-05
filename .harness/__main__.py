"""Project developer CLI, invoked as python3 .harness from the worktree."""

import sys


def main(argv):
    if sys.version_info < (3, 11):
        print("The project harness requires Python 3.11 or later.", file=sys.stderr)
        return 2
    sys.dont_write_bytecode = True
    # Clients and command consumers read UTF-8, including redirected Windows pipes.
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8")
    if argv:
        action, args = argv[0], argv[1:]
        if action == "doctor":
            import doctor
            return doctor.main(args)
        if action == "hook":
            import hook
            return hook.main(args)
        if action == "verify":
            import verification
            return verification.main(args)
        if action == "review":
            import reviews
            return reviews.main(args)
    print("usage: python3 .harness {doctor,verify,review,hook} ...", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
