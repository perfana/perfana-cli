<#
.SYNOPSIS
    Add test run config items to a Perfana test run (same as perfana-cli's config-collector event).

.DESCRIPTION
    Two ways to run it:

    1. From a perfana-cli YAML file (-ConfigFile). Every event with
       "type: config-collector-powershell" or "type: version-collector-powershell" is run, in file
       order: its PowerShell command's output is uploaded as config or set as the version.
       Connection (perfana.apiUrl/apiKey) and test (test.systemUnderTest/environment/workload)
       settings come from the same file. The test run ID is always passed separately.

    2. Manually, with one config item given on the command line (-Output, -Key, -Value, ...).

    Output modes (same as config-collector):
      key   - the whole value is stored under the key            (POST /api/config/key)
      keys  - each "key=value" line becomes its own item          (POST /api/config/keys)
      json  - a JSON document, optionally filtered by regexes     (POST /api/config/json)
    And one extra:
      version - the value becomes the test run's version (application release)
                (GET /api/test-runs/{testRunId} for the run's id, then PUT /api/test-runs/{id}/application-release)

    Command-line parameters override values from the file. Missing required values are prompted for.
    The API key comes from -ApiKey, perfana.apiKey in the file, $env:PERFANA_API_KEY, or a prompt.

    In the YAML file, ${VAR} is replaced by environment variable VAR (like perfana-cli). In commands,
    __testRunId__, __systemUnderTest__, __environment__, __workload__, __version__ and
    test.variables placeholders (__name__) are replaced.

    perfana-cli itself skips the *-powershell events, so they can sit in the same perfana.yaml
    that perfana-cli uses.

    A version upload needs the test run to exist already. While perfana-cli is still running a test,
    each of its keep-alive calls sends the version again and overwrites the one set here; use
    perfana-cli's own version-collector event for that case, or run this after the test.

.EXAMPLE
    # From a YAML file kept in the repo (see the YAML example at the end of this help)
    .\Add-PerfanaTestRunConfig.ps1 -ConfigFile .\perfana.yaml -TestRunId $testRunId

.EXAMPLE
    # Manual setup used by the next examples: $common stays the same, $testRunId differs per test run.
    $testRunId = 'my-run-001'
    $common = @{
      ApiUrl = 'https://perfana.example.com'
      SystemUnderTest = 'OptimusPrime'; Environment = 'acc'; Workload = 'loadTest'
    }
    .\Add-PerfanaTestRunConfig.ps1 @common -TestRunId $testRunId `
        -Output key -Key jvm.version -Value "21.0.2" -Tags jvm,java

.EXAMPLE
    .\Add-PerfanaTestRunConfig.ps1 @common -TestRunId $testRunId -Output version -Value '2.4.1'

.EXAMPLE
    .\Add-PerfanaTestRunConfig.ps1 @common -TestRunId $testRunId `
        -Output keys -Command 'Get-Content .\app.properties' -Tags app

.EXAMPLE
    # Equivalent of the Maven TestRunConfigCommandEventConfig "KubernetesGetDeploymentFE"
    # (afterburner cicd/gatling/pom.xml). The Maven <output>keys</output> on kubectl JSON
    # becomes -Output json here; includes/excludes are the same comma-separated filters.
    $sutConfig = 'afterburner'   # Maven ${sut-config}
    .\Add-PerfanaTestRunConfig.ps1 @common -TestRunId $testRunId `
        -Output json -Command "kubectl get deployment $sutConfig-fe-afterburner -n acme -o json" `
        -Includes env,resources,image,replicas,strategy,kubernetes `
        -Excludes status,password,TOKEN `
        -Tags kubernetes,"$sutConfig-fe"

.NOTES
    YAML example (perfana.yaml):

      perfana:
        apiUrl: "https://perfana.example.com"
        apiKey: "${PERFANA_API_KEY}"
      test:
        systemUnderTest: "OptimusPrime"
        environment: "acc"
        workload: "loadTest"
      events:
        - name: "k8s-deployment-fe"
          type: config-collector-powershell
          command: "kubectl get deployment afterburner-fe-afterburner -n acme -o json"
          output: json
          includes: [env, resources, image, replicas, strategy, kubernetes]
          excludes: [status, password, TOKEN]
          tags: [kubernetes, afterburner-fe]

        - name: "windows-info"
          type: config-collector-powershell
          command: |
            $os = Get-CimInstance Win32_OperatingSystem
            "os.caption=$($os.Caption)"
            "os.version=$($os.Version)"
          output: keys
          tags: [windows]

        - name: "app-version"
          type: version-collector-powershell
          command: "(Invoke-RestMethod http://myapp:8080/actuator/info).build.version"

    Supported YAML: block maps and lists, "[a, b]" flow lists, quoted scalars, "|" and ">" block
    scalars, comments. Not supported: anchors/aliases, "{...}" flow maps, multi-document files.
    Mutual TLS client certificates are not supported.
#>
[CmdletBinding()]
param(
    [string]   $ConfigFile,
    [string]   $TestRunId,
    [string]   $ApiUrl,
    [string]   $ApiKey,
    [string]   $SystemUnderTest,
    [string]   $Environment,
    [string]   $Workload,
    [ValidateSet('key', 'keys', 'json', 'version')] [string] $Output = 'key',
    [string]   $Key,
    [string]   $Value,
    [string]   $InputFile,
    [string]   $Command,
    [string[]] $Includes = @(),
    [string[]] $Excludes = @(),
    [string[]] $Tags = @()
)

$ErrorActionPreference = 'Stop'
$EventTypes = @{ 'config-collector-powershell' = $null; 'version-collector-powershell' = 'version' }

#region Minimal YAML reader (subset, see .NOTES)
function Remove-YamlComment([string] $s) {
    $q = $null
    for ($i = 0; $i -lt $s.Length; $i++) {
        $c = $s[$i]
        if ($q) { if ($c -eq $q) { $q = $null } }
        elseif ($c -eq '"' -or $c -eq "'") { $q = $c }
        elseif ($c -eq '#' -and ($i -eq 0 -or $s[$i - 1] -match '\s')) { return $s.Substring(0, $i).TrimEnd() }
    }
    $s.TrimEnd()
}

function ConvertFrom-YamlScalar([string] $s) {
    $s = $s.Trim()
    if ($s -match '^\[(.*)\]$') {
        $inner = $Matches[1].Trim()
        if (-not $inner) { return , @() }
        # ponytail: splits on every comma, so quoted items containing commas are not supported
        return , @($inner -split ',' | ForEach-Object { ConvertFrom-YamlScalar $_ })
    }
    if ($s -match '^"(.*)"$') { return ($Matches[1] -replace '\\"', '"' -replace '\\\\', '\') }
    if ($s -match "^'(.*)'$") { return ($Matches[1] -replace "''", "'") }
    if ($s -eq '' -or $s -eq '~' -or $s -eq 'null') { return $null }
    $s
}

function ConvertFrom-SimpleYaml([string] $Text) {
    $script:yl = @(foreach ($raw in $Text -split "`r?`n") {
        [pscustomobject]@{ Indent = $raw.Length - $raw.TrimStart(' ').Length; Raw = $raw; Text = (Remove-YamlComment $raw).Trim() }
    })
    $script:yi = 0
    Skip-YamlBlank
    if ($script:yi -ge $script:yl.Count) { return @{} }
    Read-YamlNode $script:yl[$script:yi].Indent
}

function Skip-YamlBlank { while ($script:yi -lt $script:yl.Count -and -not $script:yl[$script:yi].Text) { $script:yi++ } }

function Read-YamlNode([int] $Indent) {
    if ($script:yl[$script:yi].Text -match '^-(\s|$)') { , (Read-YamlList $Indent) } else { Read-YamlMap $Indent }
}

function Read-YamlValue([string] $Rest, [int] $Indent) {
    # Value after "key:" or "- ": inline scalar, block scalar, or nested node on the next lines.
    if ($Rest -match '^[|>][+-]?$') {
        $fold = $Rest.StartsWith('>'); $script:yi++
        $lines = @(); $blockIndent = -1
        while ($script:yi -lt $script:yl.Count) {
            $l = $script:yl[$script:yi]
            if ($l.Raw.Trim() -and $l.Indent -le $Indent) { break }
            if ($l.Raw.Trim() -and $blockIndent -lt 0) { $blockIndent = $l.Indent }
            $lines += $(if ($l.Raw.Trim()) { $l.Raw.Substring($blockIndent) } else { '' })
            $script:yi++
        }
        $txt = ($lines -join "`n").TrimEnd()
        if ($fold) { $txt = $txt -replace '(?<!\n)\n(?!\n)', ' ' }
        return $txt
    }
    if ($Rest) { $script:yi++; return (ConvertFrom-YamlScalar $Rest) }
    $script:yi++; Skip-YamlBlank
    if ($script:yi -ge $script:yl.Count) { return $null }
    $next = $script:yl[$script:yi]
    if ($next.Indent -gt $Indent -or ($next.Indent -eq $Indent -and $next.Text -match '^-(\s|$)')) {
        return (Read-YamlNode $next.Indent)
    }
    $null
}

function Read-YamlMap([int] $Indent) {
    $map = [ordered]@{}
    while ($true) {
        Skip-YamlBlank
        if ($script:yi -ge $script:yl.Count) { break }
        $l = $script:yl[$script:yi]
        if ($l.Indent -ne $Indent -or $l.Text -match '^-(\s|$)') { break }
        if ($l.Text -notmatch '^("[^"]*"|''[^'']*''|[^:]+?)\s*:(\s+(.*))?$') { throw "YAML: cannot parse line '$($l.Raw)'" }
        $k = ConvertFrom-YamlScalar $Matches[1]
        $map[$k] = Read-YamlValue "$($Matches[3])" $Indent
    }
    $map
}

function Read-YamlList([int] $Indent) {
    $list = [System.Collections.Generic.List[object]]::new()
    while ($true) {
        Skip-YamlBlank
        if ($script:yi -ge $script:yl.Count) { break }
        $l = $script:yl[$script:yi]
        if ($l.Indent -ne $Indent -or $l.Text -notmatch '^-(\s+(.*))?$') { break }
        $item = "$($Matches[2])"
        if ($item -match '^("[^"]*"|''[^'']*''|[^:\[\]"'']+?)\s*:(\s|$)') {
            # "- key: value" starts a map; treat the line as if it were indented to the key.
            $off = $l.Raw.IndexOf($item)
            $script:yl[$script:yi] = [pscustomobject]@{ Indent = $off; Raw = (' ' * $off) + $item; Text = $item }
            $list.Add((Read-YamlMap $off))
        } else {
            $list.Add((Read-YamlValue $item $Indent))
        }
    }
    $list.ToArray()
}
#endregion

function Get-Prop($Map, [string] $Name) { if ($Map -is [System.Collections.IDictionary]) { $Map[$Name] } }
function First { foreach ($a in $args) { if ($null -ne $a -and "$a" -ne '') { return $a } } }
function As-Array($v) { if ($null -eq $v) { , @() } else { , @($v | ForEach-Object { "$_" }) } }

function Invoke-ConfigCommand([string] $Cmd) {
    $global:LASTEXITCODE = 0
    $out = & ([scriptblock]::Create($Cmd)) | Out-String
    if ($LASTEXITCODE) { throw "command exited with code $LASTEXITCODE" }
    $out
}

function Invoke-Perfana([string] $Method, [string] $Uri, $Conn, [string] $Json) {
    Write-Verbose "$Method $Uri $Json"
    $req = @{ Method = $Method; Uri = $Uri; Headers = @{ Authorization = "Bearer $($Conn.ApiKey)" } }
    if ($Json) { $req.ContentType = 'application/json'; $req.Body = [Text.Encoding]::UTF8.GetBytes($Json) }
    try { Invoke-RestMethod @req }
    catch { throw "$Method $Uri failed: $($_.Exception.Message) $($_.ErrorDetails.Message)" }
}

function Set-PerfanaVersion($Conn, [string] $Version) {
    if ($Version.Length -gt 255) { throw "version is $($Version.Length) characters, Perfana allows at most 255" }
    $api = $Conn.ApiUrl.TrimEnd('/')
    if (-not $script:runUuid) {
        # The version endpoint takes the run's internal id, not the testRunId; look it up once.
        $q = 'system=' + [uri]::EscapeDataString($Conn.SystemUnderTest) +
            '&environment=' + [uri]::EscapeDataString($Conn.Environment) +
            '&workload=' + [uri]::EscapeDataString($Conn.Workload)
        $run = Invoke-Perfana GET "$api/api/test-runs/$([uri]::EscapeDataString($Conn.TestRunId))?$q" $Conn
        if (-not $run.id) { throw "test run '$($Conn.TestRunId)' not found" }
        $script:runUuid = $run.id
    }
    $json = ConvertTo-Json -InputObject @{ applicationRelease = $Version } -Compress
    $null = Invoke-Perfana PUT "$api/api/test-runs/$($script:runUuid)/application-release" $Conn $json
}

function Send-PerfanaConfig($Conn, $Evt) {
    $val = "$($Evt.Value)".Trim()
    if (-not $val) { throw 'value is empty (a failed command often prints nothing); nothing to upload' }
    if ($Evt.Output -eq 'version') { return Set-PerfanaVersion $Conn $val }

    $body = [ordered]@{
        testRunId       = $Conn.TestRunId
        systemUnderTest = $Conn.SystemUnderTest
        testEnvironment = $Conn.Environment
        workload        = $Conn.Workload
    }
    switch ($Evt.Output) {
        'key' {
            if (-not $Evt.Key) { throw 'output "key" requires a key' }
            $body.key = $Evt.Key
            $body.value = $val
        }
        'keys' {
            $items = @(foreach ($line in $val -split "`r?`n") {
                $parts = $line.Trim() -split '=', 2
                if ($parts.Count -eq 2) { [ordered]@{ key = $parts[0].Trim(); value = $parts[1].Trim() } }
            })
            if ($items.Count -eq 0) { throw 'no key=value lines found' }
            $body.configItems = $items
        }
        'json' {
            try { $null = $val | ConvertFrom-Json } catch { throw "value is not valid JSON: $_" }
            $body.json = '__RAW_JSON__'   # spliced in below so the JSON is sent untouched
            if ($Evt.Includes) { $body.includes = $Evt.Includes }
            if ($Evt.Excludes) { $body.excludes = $Evt.Excludes }
        }
        default { throw "unsupported output '$($Evt.Output)' (expected key, keys or json)" }
    }
    if ($Evt.Tags) { $body.tags = $Evt.Tags }

    $json = ConvertTo-Json -InputObject $body -Depth 10 -Compress
    if ($Evt.Output -eq 'json') { $json = $json.Replace('"__RAW_JSON__"', $val) }

    $null = Invoke-Perfana POST "$($Conn.ApiUrl.TrimEnd('/'))/api/config/$($Evt.Output)" $Conn $json
}

# --- Read the YAML file (if any) ---
$cfg = @{}
if ($ConfigFile) {
    $text = Get-Content -Raw -LiteralPath $ConfigFile
    $text = [regex]::Replace($text, '\$\{(\w+)\}', { param($m) [Environment]::GetEnvironmentVariable($m.Groups[1].Value) })
    $cfg = ConvertFrom-SimpleYaml $text
}
$perfana = Get-Prop $cfg 'perfana'
$test = Get-Prop $cfg 'test'

# --- Connection and test settings: parameter > file > prompt ---
$conn = [ordered]@{
    TestRunId       = First $TestRunId
    ApiUrl          = First $ApiUrl (Get-Prop $perfana 'apiUrl')
    ApiKey          = First $ApiKey (Get-Prop $perfana 'apiKey') $env:PERFANA_API_KEY
    SystemUnderTest = First $SystemUnderTest (Get-Prop $test 'systemUnderTest')
    Environment     = First $Environment (Get-Prop $test 'environment')
    Workload        = First $Workload (Get-Prop $test 'workload')
}
foreach ($name in @($conn.Keys)) {
    if ($conn[$name]) { continue }
    if ($name -eq 'ApiKey') {
        $secure = Read-Host 'Perfana API key' -AsSecureString
        $conn[$name] = [Runtime.InteropServices.Marshal]::PtrToStringAuto(
            [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secure))
    } else {
        $conn[$name] = Read-Host $name
    }
    if (-not $conn[$name]) { throw "$name is required." }
}

# Placeholders available in commands (same names as perfana-cli)
$placeholders = [ordered]@{
    testRunId       = $conn.TestRunId
    systemUnderTest = $conn.SystemUnderTest
    environment     = $conn.Environment
    workload        = $conn.Workload
    version         = "$(Get-Prop $test 'version')"
}
foreach ($v in @(Get-Prop $test 'variables')) {
    if (Get-Prop $v 'placeholder') { $placeholders[$v.placeholder] = "$($v.value)" }
}
function Expand-Placeholders([string] $s) {
    foreach ($k in $placeholders.Keys) { $s = $s.Replace("__${k}__", $placeholders[$k]) }
    $s
}

# --- Build the list of config uploads ---
$manual = $Value -or $InputFile -or $Command -or $Key -or $PSBoundParameters.ContainsKey('Output')
$uploads = @()

if ($ConfigFile -and -not $manual) {
    $events = @(Get-Prop $cfg 'events') | Where-Object { $EventTypes.ContainsKey("$(Get-Prop $_ 'type')") }
    if (-not $events) { throw "No events with type $($EventTypes.Keys -join ' or ') found in $ConfigFile." }
    foreach ($e in $events) {
        $uploads += [pscustomobject]@{
            Name     = First (Get-Prop $e 'name') '(unnamed)'
            Command  = Get-Prop $e 'command'
            Value    = $null
            Output   = First $EventTypes[(Get-Prop $e 'type')] (Get-Prop $e 'output') 'key'
            Key      = Get-Prop $e 'key'
            Includes = As-Array (Get-Prop $e 'includes')
            Excludes = As-Array (Get-Prop $e 'excludes')
            Tags     = As-Array (Get-Prop $e 'tags')
        }
    }
} else {
    $sources = @($Value, $InputFile, $Command) | Where-Object { $_ }
    if ($sources.Count -gt 1) { throw 'Use only one of -Value, -InputFile or -Command.' }
    if ($InputFile) { $Value = Get-Content -Raw -LiteralPath $InputFile }
    elseif (-not $Command -and -not $Value) {
        $Value = Read-Host "Value ($Output mode$(if ($Output -eq 'keys') {', separate pairs with ;'}))"
        if ($Output -eq 'keys') { $Value = $Value -replace ';', "`n" }
    }
    if ($Output -eq 'key' -and -not $Key) { $Key = Read-Host 'Config key' }
    $uploads += [pscustomobject]@{
        Name = 'manual'; Command = $Command; Value = $Value; Output = $Output; Key = $Key
        Includes = $Includes; Excludes = $Excludes; Tags = $Tags
    }
}

# --- Run ---
$failed = 0
foreach ($u in $uploads) {
    try {
        if ($u.Command) { $u.Value = Invoke-ConfigCommand (Expand-Placeholders $u.Command) }
        Send-PerfanaConfig $conn $u
        $what = if ($u.Output -eq 'version') { "version set to '$("$($u.Value)".Trim())'" } else { "config uploaded ($($u.Output))" }
        Write-Host "[$($u.Name)] $what for test run '$($conn.TestRunId)'." -ForegroundColor Green
    } catch {
        $failed++
        Write-Host "[$($u.Name)] FAILED: $_" -ForegroundColor Red
    }
}
exit [int]($failed -gt 0)
