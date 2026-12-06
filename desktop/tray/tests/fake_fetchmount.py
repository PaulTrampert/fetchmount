#!/usr/bin/env python3
"""A stand-in for the fetchmount CLI in the window's tests (FETCHMOUNT_CLI).

Its state is a JSON file ($FAKE_FETCHMOUNT_STATE) the test writes:

    rows     what `profile list --json` prints
    remotes  what `remote list --json` prints
    shows    remote name -> what `remote show NAME --json` prints
    ls       "remote:path" -> entries for `remote ls --json`; missing: fails
    scripts  "add" | "reconnect" -> the JSON lines to play; a question
             waits for an answer
    about    what `about --json` prints; licenses: what `about --licenses` prints
    diagnostics  what `diagnostics` prints
    fail     command words ("init", "start", …) -> error message

Every call is appended to the state's "calls": its arguments, the settings
line (for --json) and the answers given.
"""

import fcntl
import json
import os
import sys

STATE = os.environ["FAKE_FETCHMOUNT_STATE"]


def load():
    with open(STATE) as f:
        return json.load(f)


def record(call):
    # Under a lock (calls may run at once), replaced atomically (the test
    # reads it meanwhile).
    with open(STATE + ".lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        st = load()
        st.setdefault("calls", []).append(call)
        with open(STATE + ".tmp", "w") as f:
            json.dump(st, f)
        os.replace(STATE + ".tmp", STATE)


def out(v):
    print(json.dumps(v), flush=True)


def main(args):
    st = load()
    call = {"args": args}
    words = [a for a in args if not a.startswith("-")]
    key = " ".join(words[:2])
    if "--json" in args and key in ("remote add", "remote reconnect", "remote edit"):
        call["settings"] = json.loads(sys.stdin.readline())["settings"]
        call["answers"] = []
        fail = st.get("fail", {}).get(words[1])
        for m in st.get("scripts", {}).get(words[1], []) if words[1] != "edit" else []:
            out(m)
            if m["type"] == "question":
                line = sys.stdin.readline()
                if not line:
                    record(call)
                    out({"type": "error", "message": "cancelled"})
                    return 1
                call["answers"].append(json.loads(line)["answer"])
        record(call)
        if fail:
            out({"type": "error", "message": fail})
            return 1
        out({"type": "done"})
        return 0
    record(call)
    fail = st.get("fail", {}).get(words[0] if words[0] not in ("remote", "profile") else " ".join(words[:2]))
    if fail:
        print("Error: " + fail, file=sys.stderr)
        return 1
    if words[0] == "about":
        if "--licenses" in args:
            print(st.get("licenses", ""), end="")
        else:
            out(st.get("about", {}))
    elif key == "profile list":
        out(st.get("rows", []))
    elif key == "remote list":
        out(st.get("remotes", []))
    elif key == "remote show":
        if words[2] not in st.get("shows", {}):
            print(f'Error: no remote "{words[2]}"', file=sys.stderr)
            return 1
        out(st["shows"][words[2]])
    elif key == "diagnostics":
        print(st.get("diagnostics", ""), flush=True)
    elif key == "remote ls":
        if words[2] not in st.get("ls", {}):
            print(f"Error: listing {words[2]}: ssh: unable to authenticate", file=sys.stderr)
            return 1
        out(st["ls"][words[2]])
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
