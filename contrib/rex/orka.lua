local M = {}

local function run_orka(args, opts)
  local argv = { M.bin or "orka" }
  if M.server and M.server ~= "" then
    table.insert(argv, "--server")
    table.insert(argv, M.server)
  end
  if M.namespace and M.namespace ~= "" then
    table.insert(argv, "--namespace")
    table.insert(argv, M.namespace)
  end
  for _, a in ipairs(args) do
    table.insert(argv, a)
  end
  local r, err = rex.exec(argv, opts or { timeout = 15 })
  if err ~= nil then
    return nil, err
  end
  if not r.ok then
    local msg = r.stderr ~= "" and r.stderr or r.stdout
    return nil, msg ~= "" and msg or ("orka exited with code " .. tostring(r.code))
  end
  return r.stdout, nil
end

local function run_orka_json(args)
  local full = {}
  for _, a in ipairs(args) do
    table.insert(full, a)
  end
  table.insert(full, "-o")
  table.insert(full, "json")
  local out, err = run_orka(full)
  if err ~= nil then
    return nil, err
  end
  local decoded, dec_err = rex.json.decode(out)
  if dec_err ~= nil then
    return nil, dec_err
  end
  return decoded, nil
end

local function build_orka_argv(args)
  local argv = { M.bin or "orka" }
  if M.server and M.server ~= "" then
    table.insert(argv, "--server")
    table.insert(argv, M.server)
  end
  if M.namespace and M.namespace ~= "" then
    table.insert(argv, "--namespace")
    table.insert(argv, M.namespace)
  end
  for _, a in ipairs(args) do
    table.insert(argv, a)
  end
  return argv
end

local function open_orka_window(title, args)
  local w, err = rex.session.new_window({
    layout = rex.layout.block({
      flavor = "com.superlogical.terminal.shell",
      options = { command = build_orka_argv(args) },
    }),
  })
  if err ~= nil then
    error(err, 0)
  end
  if w and w.window_id and title and title ~= "" then
    rex.session.set_window_label({ window_id = w.window_id, label = title })
  end
  return w
end

local function extract_items(decoded)
  if type(decoded) ~= "table" then
    return {}
  end
  if type(decoded.items) == "table" then
    return decoded.items
  end
  if type(decoded.tasks) == "table" then
    return decoded.tasks
  end
  if #decoded > 0 then
    return decoded
  end
  return {}
end

local function task_name(task)
  if type(task.metadata) == "table" and task.metadata.name then
    return task.metadata.name
  end
  return task.name or ""
end

local function task_phase(task)
  if type(task.status) == "table" and task.status.phase then
    return task.status.phase
  end
  return task.phase or "Unknown"
end

local function task_agent(task)
  if type(task.spec) == "table" and type(task.spec.agentRef) == "table" and task.spec.agentRef.name then
    return task.spec.agentRef.name
  end
  return task.agent or ""
end

local function pick_task(title, status_filter)
  local args = { "task", "list", "--limit", "50" }
  if status_filter and status_filter ~= "" then
    table.insert(args, "--status")
    table.insert(args, status_filter)
  end
  local decoded, err = run_orka_json(args)
  if err ~= nil then
    error("orka task list failed: " .. err, 0)
  end
  local items = {}
  for _, t in ipairs(extract_items(decoded)) do
    local name = task_name(t)
    if name ~= "" then
      local agent = task_agent(t)
      table.insert(items, {
        id = name,
        title = name,
        subtitle = agent ~= "" and ("agent: " .. agent) or nil,
        detail = task_phase(t),
      })
    end
  end
  if #items == 0 then
    rex.log("info", "No Orka tasks found")
    return nil
  end
  local chosen = rex.ui.pick({
    title = title,
    placeholder = "Filter Orka tasks",
    items = items,
  })
  return chosen
end

function M.setup(opts)
  opts = opts or {}
  M.bin = opts.bin or "orka"
  M.server = opts.server
  M.namespace = opts.namespace

  if opts.resume ~= false then
    rex.set("resume.trust.orka_run", {
      command = { M.bin, "run", "--session", rex.match.id },
      flags = {
        ["--agent"] = { keep = true, arg = rex.match.name },
        ["--model"] = { keep = true, arg = rex.match.name },
        ["--provider"] = { keep = true, arg = rex.match.name },
        ["--namespace"] = { keep = true, arg = rex.match.name },
        ["--server"] = { keep = true, arg = rex.match.any },
        ["--kubeconfig"] = { keep = true, arg = rex.match.any },
        ["--token-file"] = { keep = true, arg = rex.match.any },
        ["--txn-token-file"] = { keep = true, arg = rex.match.any },
        ["-v"] = { keep = true },
      },
    })
    rex.set("resume.trust.orka_task_follow", {
      command = { M.bin, "task", "follow", rex.match.id },
      flags = {
        ["--after"] = { keep = true, arg = rex.match.id },
        ["--type"] = { keep = true, arg = rex.match.name },
        ["--namespace"] = { keep = true, arg = rex.match.name },
        ["--server"] = { keep = true, arg = rex.match.any },
        ["--kubeconfig"] = { keep = true, arg = rex.match.any },
        ["--token-file"] = { keep = true, arg = rex.match.any },
        ["--txn-token-file"] = { keep = true, arg = rex.match.any },
      },
    })
    rex.set("resume.trust.orka_session_follow", {
      command = { M.bin, "session", "follow", rex.match.id },
      flags = {
        ["--after"] = { keep = true, arg = rex.match.id },
        ["--type"] = { keep = true, arg = rex.match.name },
        ["--namespace"] = { keep = true, arg = rex.match.name },
        ["--server"] = { keep = true, arg = rex.match.any },
        ["--kubeconfig"] = { keep = true, arg = rex.match.any },
        ["--token-file"] = { keep = true, arg = rex.match.any },
        ["--txn-token-file"] = { keep = true, arg = rex.match.any },
      },
    })
    rex.set("resume.trust.orka_task_wait", {
      command = { M.bin, "task", "wait", rex.match.id },
      flags = {
        ["--timeout"] = { keep = true, arg = rex.match.id },
        ["--namespace"] = { keep = true, arg = rex.match.name },
        ["--server"] = { keep = true, arg = rex.match.any },
        ["--kubeconfig"] = { keep = true, arg = rex.match.any },
        ["--token-file"] = { keep = true, arg = rex.match.any },
        ["--txn-token-file"] = { keep = true, arg = rex.match.any },
      },
    })
  end

  rex.action({
    name = "orka_follow_task",
    title = "Orka: Follow Task...",
    category = "Orka",
    keywords = { "orka", "task", "follow", "events" },
    run = function()
      local name = pick_task("Follow Orka Task")
      if name == nil then
        return
      end
      open_orka_window("orka: " .. name, { "task", "follow", name })
    end,
  })

  rex.action({
    name = "orka_exec_task",
    title = "Orka: Shell into Task Workspace...",
    category = "Orka",
    keywords = { "orka", "task", "exec", "shell", "workspace" },
    run = function()
      local name = pick_task("Exec into Orka Task Workspace", "Running")
      if name == nil then
        return
      end
      open_orka_window("exec: " .. name, { "task", "exec", name, "-it", "--", "sh" })
    end,
  })

  rex.action({
    name = "orka_decide_approval",
    title = "Orka: Decide Pending Approval...",
    category = "Orka",
    keywords = { "orka", "approval", "approve", "decline" },
    run = function()
      local task = pick_task("Select Task with Pending Approval", "Running")
      if task == nil then
        return
      end
      local decoded, err = run_orka_json({ "task", "approvals", task })
      if err ~= nil then
        error("orka task approvals failed: " .. err, 0)
      end
      local items = {}
      local approvals = (type(decoded) == "table" and type(decoded.approvals) == "table") and decoded.approvals or {}
      for _, a in ipairs(approvals) do
        if type(a.status) == "string" and string.lower(a.status) == "pending" then
          local id = a.id or ""
          local tool = a.toolName or a.tool or "tool"
          local summary = a.summary or a.riskSummary or ""
          table.insert(items, {
            id = id,
            title = tool,
            subtitle = summary ~= "" and summary or id,
            detail = a.severity or "pending",
          })
        end
      end
      if #items == 0 then
        rex.log("info", "No pending approvals for task " .. task)
        return
      end
      local approval_id = rex.ui.pick({
        title = "Pending Approvals (" .. task .. ")",
        items = items,
      })
      if approval_id == nil then
        return
      end
      local decision = rex.ui.pick({
        title = "Decision for " .. approval_id,
        items = {
          { id = "approve", title = "Approve", subtitle = "Allow the pending tool call" },
          { id = "decline", title = "Decline", subtitle = "Reject the pending tool call" },
        },
      })
      if decision == nil then
        return
      end
      local reason = rex.ui.input({
        title = "Reason (optional)",
        placeholder = "Optional note recorded on the decision",
        confirm = decision == "approve" and "Approve" or "Decline",
      })
      if reason == nil then
        return
      end
      local argv = { "task", decision, task, approval_id }
      if reason ~= "" then
        table.insert(argv, "--reason")
        table.insert(argv, reason)
      end
      local _, dec_err = run_orka(argv)
      if dec_err ~= nil then
        error("orka task " .. decision .. " failed: " .. dec_err, 0)
      end
      rex.log("info", "Recorded " .. decision .. " for " .. task .. " (" .. approval_id .. ")")
    end,
  })

  rex.action({
    name = "orka_dispatch_task",
    title = "Orka: Dispatch Agent Task...",
    category = "Orka",
    keywords = { "orka", "agent", "dispatch", "create", "task" },
    run = function()
      local agents_raw, err = run_orka_json({ "agent", "list" })
      if err ~= nil then
        error("orka agent list failed: " .. err, 0)
      end
      local items = {}
      for _, a in ipairs(extract_items(agents_raw)) do
        local name = a.name or (type(a.metadata) == "table" and a.metadata.name) or ""
        if name ~= "" then
          table.insert(items, {
            id = name,
            title = name,
            subtitle = a.model or a.runtime or nil,
            detail = a.ready == false and "not ready" or "ready",
          })
        end
      end
      if #items == 0 then
        rex.log("info", "No Orka agents found")
        return
      end
      local agent = rex.ui.pick({
        title = "Choose Orka Agent",
        placeholder = "Filter agents",
        items = items,
      })
      if agent == nil then
        return
      end
      local prompt = rex.ui.input({
        title = "Task prompt for " .. agent,
        placeholder = "Describe the task...",
        confirm = "Dispatch Task",
      })
      if prompt == nil or prompt == "" then
        return
      end
      local out, create_err = run_orka({ "task", "create", "--agent", agent, "--", prompt })
      if create_err ~= nil then
        error("orka task create failed: " .. create_err, 0)
      end
      local created = string.match(out, "Task created:%s*([%w%-%._]+)")
      if created and created ~= "" then
        open_orka_window("orka: " .. created, { "task", "follow", created })
      end
    end,
  })

  rex.action({
    name = "orka_chat",
    title = "Orka: Open Chat Session",
    category = "Orka",
    keywords = { "orka", "chat", "run", "repl" },
    run = function()
      open_orka_window("orka chat", { "run" })
    end,
  })
end

return M
