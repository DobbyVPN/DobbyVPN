# Embedded only in experimental Windows builds. Use DNS Client cmdlets exclusively.
$ErrorActionPreference = 'Stop'
# Diagnostic artifacts must never install a policy on an unrelated machine.
if ($env:COMPUTERNAME -ne 'DOBBYTEST') { return }
if (![Security.Principal.WindowsIdentity]::GetCurrent().IsSystem) { exit 10 }
$env:PSModulePath = "$PSHOME\Modules"
Import-Module DnsClient
$request = [Console]::ReadLine() | ConvertFrom-Json
# A deferred MSI action may inherit the installing user's profile even
# under SYSTEM. Use the same private directory as the native service.
$root = Join-Path ([Environment]::SystemDirectory) 'config\systemprofile\AppData\Local'
if (!$root -or ![IO.Directory]::Exists($root)) { exit 11 }
# SYSTEM's private profile, shared by the service and deferred MSI action.
$path = Join-Path $root 'DobbyVPN-NRPT-v1.json'
function Save-Journal($j) {
    $tmp = "$path.$([Guid]::NewGuid()).tmp"
    $bytes = [Text.Encoding]::UTF8.GetBytes(($j | ConvertTo-Json -Compress))
    $f = [IO.File]::Open($tmp,'CreateNew','Write','None')
    try { $f.Write($bytes,0,$bytes.Length); $f.Flush($true) } finally { $f.Dispose() }
    if ([IO.File]::Exists($path)) { [IO.File]::Replace($tmp,$path,"$tmp.bak"); [IO.File]::Delete("$tmp.bak") }
    else { [IO.File]::Move($tmp,$path) }
}
function Assert-Rule($rule,$j) {
    $tag = "DobbyVPN-v1-$($j.owner)"
    if (!$rule.Name -or ($j.id -and $rule.Name -ne $j.id) -or
        $rule.DisplayName -cne $tag -or $rule.Comment -cne $tag -or
        ($rule.Namespace -join ',') -ne '.' -or
        ($rule.NameServers -join ',') -ne ($j.servers -join ',') -or
        $rule.Version -ne 2 -or $rule.NameEncoding -ne 'Disable' -or
        $rule.DnsSecEnabled -or $rule.DirectAccessEnabled) { throw 'rule conflict' }
    foreach ($field in $rule.CimInstanceProperties) {
        if ($field.Name -notin @('Name','Comment','DisplayName','Namespace','NameServers','Version','NameEncoding','DnsSecEnabled','DirectAccessEnabled') -and
            $null -ne $field.Value -and [string]$field.Value -ne '') { throw 'additional policy' }
    }
}
function Effective { Get-DnsClientNrptPolicy -Effective }
function Assert-NoOrphan {
    if (@(Get-DnsClientNrptRule | Where-Object { $_.Comment -like 'DobbyVPN-v*-*' -or $_.DisplayName -like 'DobbyVPN-v*-*' }).Count) { exit 21 }
}
function Apply-Rule {
    Assert-NoOrphan
    if (Test-Path -LiteralPath $path) { throw 'pending recovery' }
    if ($request.owner -cnotmatch '^[a-f0-9]{32}$' -or !$request.servers.Count) { throw 'invalid intent' }
    if ((Get-CimInstance Win32_ComputerSystem).PartOfDomain -or
        @(Get-DnsClientNrptRule).Count -or @(Effective).Count) { exit 20 }
    $j = @{version=1;owner=$request.owner;servers=$request.servers;id=''}
    $tag = "DobbyVPN-v1-$($j.owner)"
    Save-Journal $j
    $rule = Add-DnsClientNrptRule -Namespace '.' -NameServers $j.servers -DisplayName $tag -Comment $tag -PassThru
    $j.id = $rule.Name
    Save-Journal $j
    $all = @(Get-DnsClientNrptRule)
    if ($all.Count -ne 1) { throw 'policy changed' }
    Assert-Rule $all[0] $j
    $actual = @(Effective)
    if ($actual.Count -ne 1 -or ($actual[0].Namespace -join ',') -ne '.' -or
        ($actual[0].NameServers -join ',') -ne ($j.servers -join ',')) { throw 'not effective' }
}
function Remove-Owned {
    if (!(Test-Path -LiteralPath $path)) { Assert-NoOrphan; return }
    if ($request.action -eq 'check') { throw 'missing protection' }
    $j = [IO.File]::ReadAllText($path) | ConvertFrom-Json
    if ($j.version -ne 1 -or $j.owner -cnotmatch '^[a-f0-9]{32}$' -or !$j.servers.Count) { throw 'unknown journal' }
    if ($request.action -eq 'close' -and $j.owner -cne $request.owner) { throw 'stale owner' }
    $tag = "DobbyVPN-v1-$($j.owner)"
    $rows = @(Get-DnsClientNrptRule | Where-Object { $_.Name -eq $j.id -or $_.Comment -eq $tag -or $_.DisplayName -eq $tag })
    if ($rows.Count -gt 1) { throw 'ambiguous owner' }
    if ($rows.Count -eq 1) {
        Assert-Rule $rows[0] $j
        Remove-DnsClientNrptRule -Name $rows[0].Name -Force
    }
    if (@(Get-DnsClientNrptRule | Where-Object { $_.Name -eq $j.id -or $_.Comment -eq $tag -or $_.DisplayName -eq $tag }).Count -or
        @(Effective | Where-Object { $_.Namespace -contains '.' -and ($_.NameServers -join ',') -eq ($j.servers -join ',') }).Count) {
        throw 'cleanup unconfirmed'
    }
    Assert-NoOrphan
    [IO.File]::Delete($path)
}
$lock = [IO.File]::Open("$path.lock",'OpenOrCreate','ReadWrite','None')
try {
    if ($request.action -eq 'apply') { Apply-Rule }
    elseif ($request.action -in @('check','close','recover','uninstall')) { Remove-Owned }
    else { throw 'invalid action' }
} catch {
    switch ($_.Exception.Message) {
        'pending recovery' {exit 22}
        'rule conflict' {exit 23}
        'additional policy' {exit 24}
        'not effective' {exit 25}
        'missing protection' {exit 26}
        'stale owner' {exit 27}
        'cleanup unconfirmed' {exit 28}
        default {exit 29}
    }
} finally { $lock.Dispose() }
