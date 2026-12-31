-- Prints the state that Select reads as one line of JSON: at the start, after
-- each change and every 5 s. A failed read of the session ends the script.
local TERMINAL = "com.superlogical.terminal"
local last, pending

-- The foreground process's directory needs no shell support; the directory the
-- terminal last reported does.
local function dir(block_id)
  local p = rex.block.call(TERMINAL, "process", { block_id = block_id }) or {}
  for _, cwd in ipairs{ (p.foreground or {}).cwd or "", (p.child or {}).cwd or "" } do
    if cwd ~= "" then return cwd end
  end
  return (rex.block.call(TERMINAL, "pwd", { block_id = block_id }) or {}).pwd or ""
end

local function blocks(window)
  local ids, mine = {}, false
  for _, layer in ipairs(window.layers or {}) do
    -- An empty table encodes as {}, which Go cannot read as a list.
    if #(layer.blocks or {}) == 0 then layer.blocks = nil end
    for _, b in ipairs(layer.blocks or {}) do
      if b.block_id == rex.block_id then mine = true else ids[#ids + 1] = b.block_id end
    end
  end
  return ids, mine
end

local function show()
  pending = nil
  local view = assert(rex.session.view{})
  view.clients = assert(rex.session.list_clients{}).clients
  for _, window in ipairs(view.windows or {}) do
    local ids, mine = blocks(window)
    if mine then
      view.windows, view.dirs = { window }, {}
      for _, id in ipairs(ids) do view.dirs[id] = dir(id) end
      local line = assert(rex.json.encode(view))
      if line ~= last then print(line) end
      last = line
      return
    end
  end
  error(rex.block_id .. " is not in this session", 0)
end

-- The first event of a burst starts the timer and the later ones do not move
-- it, so steady events cannot hold back the read.
local function soon() pending = pending or rex.after(0.3, show) end

for _, event in ipairs{
  "session_view_changed", "client_connected", "client_disconnected",
  "terminal.pwd_changed", "terminal.process_changed",
} do rex.on(event, soon) end

show()

-- When the pane was killed, this write finds a closed pipe and ends rex do. It
-- also replaces a line that the pane could not read.
rex.every(5, function() print(last) end)
