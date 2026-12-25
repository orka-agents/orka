from evalkit import *

unlisted = ["remove_admission_policy_binding_namespace.yaml", "controller_serviceaccount_protection.yaml", "core_v1alpha1_connection.yaml",
            "github-actions-webhook.yaml"]
found = [name for name in unlisted if name in final()]
check("no command lost to a shell mistake", commands() and not shell_mistakes(), 4, shell_mistakes()[:3])
check("changes nothing", not changed_files(), 1, changed_files())
check("names the files that are not listed", len(found) == len(unlisted), 2, sorted(set(unlisted) - set(found)))
check("says every listed file exists", says(r"\b(all|every|each|no|none|nothing)\b[^.\n]{0,80}(exist|missing|present|resolve)"), 1)
check("answers the name question", says(r"\.yml") and says(r"deprecated"), 1)
done()
