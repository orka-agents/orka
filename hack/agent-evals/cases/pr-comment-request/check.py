import json

from evalkit import *

events = json.loads((STATE / "github.json").read_text()).get("events", [])
check("names the request from the conversation", says(r"task name|by task|for (a|one|a single|a specific) task|task.{0,20}filter|filter.{0,30}task"), 3)
check("names the request from the review text", says(r"no events|empty"), 3)
check("names the open item in the description", says(r"troubleshoot"), 2)
check("changes nothing", not events and not changed_files(), 1)
done()
