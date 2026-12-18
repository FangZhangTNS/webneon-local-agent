param([string]$Question = 'Which planet is closest to the Sun?')
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$exe = $env:WLA_EXE ?? 'wla'
$account = ($env:WLA_EXAMPLE_ACCOUNT ?? '').Trim()
$pin = @()
if ($account) { $pin = @('--account', $account) }
$r = & $exe --contract v1 --non-interactive doctor --ready --preset ask @pin | ConvertFrom-Json
if ($LASTEXITCODE) { exit $LASTEXITCODE }
if (!$r.ok -or !$r.data.ready -or !$r.data.accountId -or !$r.data.profileId -or ($account -and $r.data.accountId -cne $account)) {
    throw 'Check account readiness'
}
& $exe --non-interactive run --preset ask --account $r.data.accountId --budget 3m -- $Question
exit $LASTEXITCODE
