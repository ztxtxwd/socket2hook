# Add or remove the app's CLI folder in the current user's PATH.
#
# The installer (packaging/windows/installer.nsh) passes the folder in
# MYGO_PATH_DIR and the action in MYGO_PATH_ACTION ("add" or "remove").
# The folder this installer added is recorded under
# HKCU\Software\socket2hook\Installer\PathAdded, so that uninstall
# removes only that entry and leaves alone a path the user added by hand.
# The installer broadcasts WM_SETTINGCHANGE afterwards; PATH changes apply
# to terminals started after that.

$ErrorActionPreference = 'Stop'

$dir = [string]$env:MYGO_PATH_DIR
$action = [string]$env:MYGO_PATH_ACTION
if (-not $dir) { exit 0 }
$dir = $dir.TrimEnd('\')

$root = [Microsoft.Win32.Registry]::CurrentUser
$envKey = $root.OpenSubKey('Environment', $true)
if (-not $envKey) {
    if ($action -ne 'add') { exit 0 }
    $envKey = $root.CreateSubKey('Environment')
}

$stateKey = $root.CreateSubKey('Software\socket2hook\Installer')
$prev = [string]$stateKey.GetValue('PathAdded', '')

$path = ''
$kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
if (@($envKey.GetValueNames()) -contains 'Path') {
    try {
        $kind = $envKey.GetValueKind('Path')
        $path = [string]$envKey.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    } catch {
        # A Path that cannot be read is left untouched rather than risked.
        $envKey.Close()
        $stateKey.Close()
        exit 0
    }
}

$entries = @()
foreach ($entry in ($path -split ';')) {
    if ($entry -ne '') { $entries += $entry }
}

$changed = $false
if ($action -eq 'add') {
    # A previous install into another folder: move the entry.
    if ($prev -and ($prev.TrimEnd('\') -ine $dir)) {
        $kept = @()
        foreach ($entry in $entries) {
            if ($entry.TrimEnd('\') -ieq $prev.TrimEnd('\')) { $changed = $true } else { $kept += $entry }
        }
        $entries = $kept
    }
    $found = $false
    foreach ($entry in $entries) {
        if ($entry.TrimEnd('\') -ieq $dir) { $found = $true }
    }
    if (-not $found) {
        $entries += $dir
        $changed = $true
        # Record only a folder this installer added: uninstall then leaves
        # an entry the user added by hand alone.
        $stateKey.SetValue('PathAdded', $dir, [Microsoft.Win32.RegistryValueKind]::String)
    } elseif ($prev -and ($prev.TrimEnd('\') -ine $dir)) {
        # The old entry is gone, and this folder was already on PATH by
        # other means: nothing here belongs to the installer any more.
        $stateKey.DeleteValue('PathAdded', $false)
    }
} else {
    if (-not $prev) {
        $envKey.Close()
        $stateKey.Close()
        exit 0
    }
    $kept = @()
    foreach ($entry in $entries) {
        if ($entry.TrimEnd('\') -ieq $prev.TrimEnd('\')) { $changed = $true } else { $kept += $entry }
    }
    $entries = $kept
    $stateKey.DeleteValue('PathAdded', $false)
}

if ($changed) {
    $envKey.SetValue('Path', ($entries -join ';'), $kind)
}
$envKey.Close()
$stateKey.Close()
exit 0
