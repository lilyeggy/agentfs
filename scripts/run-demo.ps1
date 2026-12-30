# One-command Windows demo for AgentFS (HTTP only).
# Builds and starts agentfsd on a temp database, then exercises workspace
# creation with readonly_prefixes, file/state writes, tree/read, clone and
# independent COW writes. Always stops the daemon and removes temp files.
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Net.Http

$Root = Split-Path -Parent $PSScriptRoot
Set-Location $Root

$Port = if ($env:PORT) { $env:PORT } else { '8790' }
$Base = "http://127.0.0.1:$Port"
$Tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("agentfs-demo-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $Tmp | Out-Null
$Exe = Join-Path $Tmp 'agentfsd.exe'
$OutLog = Join-Path $Tmp 'daemon.out.log'
$ErrLog = Join-Path $Tmp 'daemon.err.log'
$Proc = $null
$Client = New-Object System.Net.Http.HttpClient
$Client.Timeout = [TimeSpan]::FromSeconds(5)

function Send-Req {
    param([string]$Method, [string]$Path, $Body = $null, [hashtable]$Headers = @{})
    $req = New-Object System.Net.Http.HttpRequestMessage((New-Object System.Net.Http.HttpMethod($Method)), ($Base + $Path))
    if ($null -ne $Body) {
        $bytes = [System.Text.Encoding]::UTF8.GetBytes($Body)
        $content = New-Object System.Net.Http.ByteArrayContent(,$bytes)
        if ($Headers.ContainsKey('Content-Type')) {
            $content.Headers.ContentType = [System.Net.Http.Headers.MediaTypeHeaderValue]::Parse($Headers['Content-Type'])
        }
        $req.Content = $content
    }
    foreach ($k in $Headers.Keys) {
        if ($k -eq 'Content-Type') { continue }
        [void]$req.Headers.TryAddWithoutValidation($k, $Headers[$k])
    }
    $resp = $Client.SendAsync($req).GetAwaiter().GetResult()
    $raw = $resp.Content.ReadAsByteArrayAsync().GetAwaiter().GetResult()
    $text = [System.Text.Encoding]::UTF8.GetString($raw)
    return @{ Status = [int]$resp.StatusCode; Body = $text; Headers = $resp.Headers }
}

function Header-Val {
    param($Resp, [string]$Name)
    $vals = $null
    if ($Resp.Headers.TryGetValues($Name, [ref]$vals)) {
        return ($vals | Select-Object -First 1)
    }
    return ''
}

function Fail {
    param([string]$Msg)
    Write-Host "DEMO FAIL: $Msg" -ForegroundColor Red
    if (Test-Path $ErrLog) { Get-Content $ErrLog | ForEach-Object { Write-Host $_ } }
    throw $Msg
}

try {
    Write-Host '== building agentfsd =='
    & go build -o $Exe ./cmd/agentfsd
    if ($LASTEXITCODE -ne 0) { Fail 'go build failed' }

    Write-Host "== starting daemon on $Base (HTTP only, db=$Tmp\demo.db) =="
    $Db = Join-Path $Tmp 'demo.db'
    $Proc = Start-Process -FilePath $Exe -ArgumentList @('--addr', "127.0.0.1:$Port", '--db', $Db, '--fuse-root=') -PassThru -RedirectStandardOutput $OutLog -RedirectStandardError $ErrLog -NoNewWindow

    $ready = $false
    for ($i = 0; $i -lt 100; $i++) {
        try {
            $h = Send-Req 'GET' '/healthz'
            if ($h.Status -eq 200) { $ready = $true; break }
        } catch { }
        if ($Proc.HasExited) { break }
        Start-Sleep -Milliseconds 100
    }
    if (-not $ready) { Fail 'daemon did not become ready' }

    Write-Host '== 1. create workspace w1 with readonly_prefixes=["/.agent"] =='
    $r = Send-Req 'POST' '/v1/workspaces' '{"id":"w1","readonly_prefixes":["/.agent"]}' @{ 'Content-Type' = 'application/json' }
    Write-Host "$($r.Status) $($r.Body)"
    if ($r.Status -ne 200) { Fail "create status=$($r.Status)" }

    Write-Host '== 2. PUT file and state =='
    $r = Send-Req 'PUT' '/v1/workspaces/w1/file?path=notes/hello.txt' 'hello from agentfs demo'
    Write-Host "$($r.Status) $($r.Body)"
    if ($r.Status -ne 200) { Fail "put file status=$($r.Status)" }
    $r = Send-Req 'PUT' '/v1/workspaces/w1/state' '{"phase":"planning","step":0}' @{ 'Content-Type' = 'application/json'; 'If-None-Match' = '*' }
    Write-Host "$($r.Status) $($r.Body)"
    if ($r.Status -ne 200) { Fail "put state status=$($r.Status)" }

    Write-Host '== 3. read file, state, list and tree =='
    $r = Send-Req 'GET' '/v1/workspaces/w1/read?path=notes/hello.txt'
    Write-Host "read: $($r.Status) $($r.Body)"
    if ($r.Status -ne 200 -or $r.Body -ne 'hello from agentfs demo') { Fail 'read file mismatch' }
    $r = Send-Req 'GET' '/v1/workspaces/w1/state'
    Write-Host "state: $($r.Status) $($r.Body)"
    $r = Send-Req 'GET' '/v1/workspaces/w1/list?path='
    Write-Host "list: $($r.Status) $($r.Body)"
    $r = Send-Req 'GET' '/v1/workspaces/w1/tree?path='
    Write-Host "tree: $($r.Status) $($r.Body)"

    Write-Host '== 4. clone w1 -> w2 =='
    $r = Send-Req 'POST' '/v1/workspaces/w1/clone' '{"id":"w2"}' @{ 'Content-Type' = 'application/json' }
    Write-Host "$($r.Status) $($r.Body)"
    if ($r.Status -ne 200) { Fail "clone status=$($r.Status)" }

    Write-Host '== 5. write w1 after clone; w2 must keep original =='
    $r = Send-Req 'PUT' '/v1/workspaces/w1/file?path=notes/hello.txt' 'changed only in w1'
    Write-Host "w1 write: $($r.Status) $($r.Body)"
    $r = Send-Req 'GET' '/v1/workspaces/w1/read?path=notes/hello.txt'
    Write-Host "w1: $($r.Status) $($r.Body)"
    $r = Send-Req 'GET' '/v1/workspaces/w2/read?path=notes/hello.txt'
    Write-Host "w2: $($r.Status) $($r.Body)"
    if ($r.Status -ne 200 -or $r.Body -ne 'hello from agentfs demo') { Fail 'clone isolation broken' }

    Write-Host '== 6. write w2-only file and patch w2 state =='
    $r = Send-Req 'PUT' '/v1/workspaces/w2/file?path=w2-only.txt' 'only in w2'
    Write-Host "$($r.Status) $($r.Body)"
    $r = Send-Req 'PATCH' '/v1/workspaces/w2/state' '{"step":1,"phase":"editing"}' @{ 'Content-Type' = 'application/json' }
    Write-Host "$($r.Status) $($r.Body)"

    Write-Host '== 7. readonly_prefix check: generic PUT to .agent must be 403 =='
    $r = Send-Req 'PUT' '/v1/workspaces/w1/file?path=.agent/state.json' '{}'
    Write-Host "$($r.Status) $($r.Body)"
    if ($r.Status -ne 403) { Fail "expected 403, got $($r.Status)" }

    Write-Host '== DEMO PASS =='
}
finally {
    if ($null -ne $Proc -and -not $Proc.HasExited) {
        try { Stop-Process -Id $Proc.Id -Force -ErrorAction SilentlyContinue } catch { }
        try { Wait-Process -Id $Proc.Id -Timeout 5 -ErrorAction SilentlyContinue } catch { }
    }
    if ($null -ne $Client) { $Client.Dispose() }
    Remove-Item -Recurse -Force $Tmp -ErrorAction SilentlyContinue
}
