-- Only the loopback checker sees these requests. No client headers, identity or body.
local args = {...}
local limit, port = assert(tonumber(args[1])), assert(tonumber(args[2]))
local slots = {}
local function now()
    local t = core.now()
    return t.sec * 1000 + math.floor(t.usec / 1000)
end

local function check(i)
    local socket = core.tcp()
    socket:settimeout(0.5)
    if not socket:connect('127.0.0.1', port) then socket:close(); return false end
    local sent = socket:send('GET ' .. args[i+3] .. ' HTTP/1.0\r\nHost: localhost\r\n\r\n')
    local line = sent and socket:receive('*l')
    socket:close()
    return line and line:match('^HTTP/1%.[01] 200 ')
end

-- At most one additional local probe at a time. Contenders share the next
-- result only if its check began after their arrival. Never cache a success.
local busy, serial, verified = nil, 0, nil

core.register_action('quorum-wait', {'http-req'}, function(txn)
    local start = now()
    local slot
    for i = 1, limit do
        if not slots[i] or slots[i] <= start then slot = i; break end
    end
    if not slot then return end
    -- Expire abandoned slots even if HAProxy destroys the coroutine on disconnect.
    local deadline = start + 4000
    slots[slot] = deadline
    local before = {}
    for i = 0, 2 do before[i] = core.get_var('proc.gptadmin_probe' .. i) end
    local seen = serial
    local fast = true
    while now() < deadline do
        local i = core.get_var('proc.gptadmin_leader')
        if i then
            local ready = core.get_var('proc.gptadmin_ready' .. i)
            local fresh = (verified == i and serial > seen) or
                (ready and ready ~= before[i] and ready == core.get_var('proc.gptadmin_probe' .. i))
            if not fresh and fast and (not busy or busy <= now()) and now() + 500 < deadline then
                fast = false
                serial = serial + 1
                local attempt = serial
                busy, verified = now() + 1000, nil
                local ok = check(i)
                if attempt == serial then
                    busy = nil
                    if ok then verified, fresh = i, true end
                end
            end
            -- http-check sets variables just before HAProxy marks the server UP.
            if fresh and i == core.get_var('proc.gptadmin_leader') and now() < deadline and
                    core.backends['gptadmin_quorum_voter' .. (i+1)].servers.physical:get_stats().status == 'UP' then
                txn:set_var('txn.quorum_remaining', start + 5000 - now())
                txn:set_var('txn.quorum_route', i)
                break
            end
        end
        core.msleep(10)
    end
    if slots[slot] == deadline then slots[slot] = nil end
end)
