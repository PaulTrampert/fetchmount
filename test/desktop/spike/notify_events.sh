#!/bin/bash
python3 -c 'import json,os; d=json.load(open(os.path.expanduser("~/notify-result.json"))); print("id", d.get("id"), "events", d["events"])'
