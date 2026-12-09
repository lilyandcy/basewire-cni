<#
.SYNOPSIS
    Packages basewire binaries & systemd configs into a SHA-256-verified tarball,
    stages it to a private Azure Storage container (either UAMI RBAC or short-lived read-only HTTPS SAS),
    and creates an AKS Prepared Image Specification (PIS) version.
#>
param(
    [string]$Subscription = "",
    [string]$ResourceGroup = "basewire-rg",
    [string]$Location = "westus3",
    [string]$PisName = "basewire-pis",
    [string]$PisVersion = "v1",
    [ValidateSet("sas", "uami")]
    [string]$AuthMode = "sas",
    [int]$SasExpiryHours = 2,
    [string]$StorageAccountName = "",
    [string]$UamiName = "basewire-pis-uami",
    [string]$ContainerName = "basewire",
    [ValidateSet("systemd", "daemonset")]
    [string]$StartupMode = "systemd",
    [string]$BootstrapImage = "",
    [string]$WorkloadImage = "",
    [string]$OutDir = ""
)

$ErrorActionPreference = "Stop"
$azureCli = Get-Command az -CommandType Application | Select-Object -First 1 -ExpandProperty Source
function Invoke-PisAz {
    $azureArgs = @($args)
    if ($Subscription -and $azureArgs[0] -ne "ad") { $azureArgs += @("--subscription", $Subscription) }
    & $azureCli @azureArgs
}
if ($StartupMode -eq "daemonset" -and -not $BootstrapImage) {
    throw "DaemonSet mode requires -BootstrapImage pinned by SHA-256 digest."
}
foreach ($image in @($BootstrapImage, $WorkloadImage)) {
    if ($image -and $image -notmatch '^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$') {
        throw "Experiment images must use an immutable registry/repository@sha256:digest reference."
    }
}
$root = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
if (-not $OutDir) {
    $OutDir = Join-Path $env:TEMP "basewire-pis-out"
}
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

$cniBin = Join-Path $root "bin\basewire"
$agentBin = Join-Path $root "bin\basewire-agent"
if (-not (Test-Path $cniBin) -or -not (Test-Path $agentBin)) {
    throw "Static Linux binaries not found in bin\. Run scripts\build.ps1 first."
}

# 1. Build POSIX tar.gz bundle with Unix LF line endings on all systemd/sysctl files.
$bundlePath = Join-Path $OutDir "basewire-pis-bundle.tar.gz"
$pyScript = @'
import io, os, sys, tarfile

root, out_tar = sys.argv[1], sys.argv[2]
files = [
    (os.path.join(root, "bin", "basewire"), "opt/cni/bin/basewire", 0o755, False),
    (os.path.join(root, "bin", "basewire-agent"), "usr/local/bin/basewire-agent", 0o755, False),
    (os.path.join(root, "deploy", "systemd", "basewire-agent.service"), "etc/systemd/system/basewire-agent.service", 0o644, True),
    (os.path.join(root, "deploy", "systemd", "run-basewire-agent.sh"), "usr/local/lib/basewire/run-agent.sh", 0o755, True),
    (os.path.join(root, "deploy", "systemd", "10-basewire.link"), "etc/systemd/network/10-basewire.link", 0o644, True),
    (os.path.join(root, "deploy", "systemd", "99-basewire.conf"), "etc/sysctl.d/99-basewire.conf", 0o644, True),
]
with tarfile.open(out_tar, "w:gz", format=tarfile.PAX_FORMAT) as tf:
    for src, dst, mode, normalize_lf in files:
        data = open(src, "rb").read()
        if normalize_lf:
            data = data.replace(b"\r\n", b"\n")
        ti = tarfile.TarInfo(name=dst)
        ti.size = len(data)
        ti.mode = mode
        ti.uid = 0
        ti.gid = 0
        ti.uname = "root"
        ti.gname = "root"
        tf.addfile(ti, io.BytesIO(data))
print(f"Wrote {out_tar} ({os.path.getsize(out_tar)} bytes)")
'@
$pyScript | python - $root $bundlePath
if ($LASTEXITCODE -ne 0) { throw "Failed to create bundle tarball" }

$bundleSha = (Get-FileHash -Path $bundlePath -Algorithm SHA256).Hash.ToLower()
$cniSha    = (Get-FileHash -Path $cniBin -Algorithm SHA256).Hash.ToLower()
$agentSha  = (Get-FileHash -Path $agentBin -Algorithm SHA256).Hash.ToLower()
$launcherText = (Get-Content -Raw (Join-Path $root "deploy\systemd\run-basewire-agent.sh")) -replace "`r`n", "`n"
$hasher = [Security.Cryptography.SHA256]::Create()
try {
    $launcherSha = [BitConverter]::ToString($hasher.ComputeHash([Text.Encoding]::UTF8.GetBytes($launcherText))).Replace("-", "").ToLower()
} finally {
    $hasher.Dispose()
}
Write-Host "SHA-256 bundle=$bundleSha"
Write-Host "SHA-256 cni   =$cniSha"
Write-Host "SHA-256 agent =$agentSha"

# 2. Ensure RG and private Storage Account exist (skip creation when targeting an existing MC_* RG).
$rgExists = (Invoke-PisAz group exists --name $ResourceGroup --only-show-errors).Trim()
if ($rgExists -ne "true") {
    Invoke-PisAz group create --name $ResourceGroup --location $Location --only-show-errors | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to create resource group $ResourceGroup" }
}

if (-not $StorageAccountName) {
    $suffix = (Get-Date -Format "MMddHHmm")
    $StorageAccountName = "basewire$suffix".ToLower()
}

$allowSharedKey = if ($AuthMode -eq "sas") { "true" } else { "false" }
Write-Host "Ensuring private Storage Account $StorageAccountName in $Location (authMode=$AuthMode)..."
$sa = Invoke-PisAz storage account create `
    --resource-group $ResourceGroup `
    --name $StorageAccountName `
    --location $Location `
    --sku Standard_LRS `
    --kind StorageV2 `
    --min-tls-version TLS1_2 `
    --allow-blob-public-access false `
    --allow-shared-key-access $allowSharedKey `
    -o json | ConvertFrom-Json
if ($LASTEXITCODE -ne 0) { throw "Failed to create/update storage account $StorageAccountName" }

$uami = $null
$uamiClientId = ""
$blobName = "basewire-pis-bundle-$bundleSha.tar.gz"
$bundleBaseUrl = "https://$StorageAccountName.blob.core.windows.net/$ContainerName/$blobName"
$bundleFetchUrl = $bundleBaseUrl

if ($AuthMode -eq "uami") {
    $uami = Invoke-PisAz identity create --resource-group $ResourceGroup --name $UamiName --location $Location -o json | ConvertFrom-Json
    if ($LASTEXITCODE -ne 0) { throw "Failed to create UAMI $UamiName" }
    $uamiClientId = $uami.clientId

    $meObjId = Invoke-PisAz ad signed-in-user show --query id -o tsv
    if ($LASTEXITCODE -ne 0 -or -not $meObjId) { throw "Failed to resolve signed-in user's object ID" }
    $meObjId = $meObjId.Trim()
    Invoke-PisAz role assignment create --assignee-object-id $meObjId --assignee-principal-type User --role "Storage Blob Data Contributor" --scope $sa.id --only-show-errors | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to assign Storage Blob Data Contributor to current user" }
    Invoke-PisAz role assignment create --assignee-object-id $uami.principalId --assignee-principal-type ServicePrincipal --role "Storage Blob Data Reader" --scope $sa.id --only-show-errors | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to assign Storage Blob Data Reader to PIS UAMI" }

    $uploaded = $false
    for ($i = 1; $i -le 18; $i++) {
        Invoke-PisAz storage container create --account-name $StorageAccountName --name $ContainerName --auth-mode login --only-show-errors 2>$null | Out-Null
        if ($LASTEXITCODE -eq 0) {
            Invoke-PisAz storage blob upload `
                --account-name $StorageAccountName `
                --container-name $ContainerName `
                --name $blobName `
                --file $bundlePath `
                --overwrite `
                --auth-mode login `
                --only-show-errors | Out-Null
            if ($LASTEXITCODE -eq 0) {
                $uploaded = $true
                break
            }
        }
        Write-Host "Waiting for Storage Blob RBAC propagation ($i/18)..."
        Start-Sleep -Seconds 10
    }
    if (-not $uploaded) { throw "Failed to upload bundle to private storage container" }
} else {
    $key = (Invoke-PisAz storage account keys list --resource-group $ResourceGroup --account-name $StorageAccountName --query "[0].value" -o tsv).Trim()
    if (-not $key) { throw "Failed to read storage account key" }

    Invoke-PisAz storage container create --account-name $StorageAccountName --name $ContainerName --account-key $key --only-show-errors | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to create storage container" }

    Invoke-PisAz storage blob upload `
        --account-name $StorageAccountName `
        --container-name $ContainerName `
        --name $blobName `
        --file $bundlePath `
        --overwrite `
        --account-key $key `
        --only-show-errors | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Failed to upload bundle blob" }

    $expiry = (Get-Date).ToUniversalTime().AddHours($SasExpiryHours).ToString("yyyy-MM-ddTHH:mm:ssZ")
    $sas = (Invoke-PisAz storage blob generate-sas `
        --account-name $StorageAccountName `
        --container-name $ContainerName `
        --name $blobName `
        --permissions r `
        --expiry $expiry `
        --https-only `
        --account-key $key `
        -o tsv).Trim()
    if (-not $sas) { throw "Failed to generate read-only blob SAS" }
    $bundleFetchUrl = "${bundleBaseUrl}?${sas}"
    Write-Host "Uploaded bundle and generated short-lived read-only HTTPS SAS (expires $expiry)."
}

# 3. Render customization script JSON (strict Unix LF endings).
$scriptTemplate = (Get-Content -Raw -Path (Join-Path $PSScriptRoot "install-basewire.sh")) -replace "`r`n", "`n"
$renderedScript = $scriptTemplate `
    -replace "__AUTH_MODE__", $AuthMode `
    -replace "__BUNDLE_URL__", $bundleFetchUrl `
    -replace "__UAMI_CLIENT_ID__", $uamiClientId `
    -replace "__BUNDLE_SHA256__", $bundleSha `
    -replace "__CNI_BIN_SHA256__", $cniSha `
    -replace "__AGENT_BIN_SHA256__", $agentSha `
    -replace "__STARTUP_MODE__", $StartupMode `
    -replace "__PIS_VERSION__", $PisVersion

$scriptsSpecPath = Join-Path $OutDir "customization-scripts.json"
$specObj = @(
    @{
        name             = "install-basewire"
        executionPoint   = "NodeImageBuildTime"
        scriptType       = "Bash"
        script           = $renderedScript
        postScriptAction = "None"
    }
)
ConvertTo-Json -InputObject $specObj -Depth 4 | Set-Content -Path $scriptsSpecPath -Encoding utf8

# 4. Create the AKS Prepared Image Specification resource.
Write-Host "Creating AKS Prepared Image Specification $PisName (version $PisVersion) in $Location..."
$pisArgs = @(
    "aks", "prepared-image-specification", "create",
    "--resource-group", $ResourceGroup,
    "--name", $PisName,
    "--location", $Location,
    "--version", $PisVersion,
    "--customization-scripts", "@$scriptsSpecPath",
    "-o", "json"
)
if ($uami) {
    $pisArgs += @("--assign-identity", $uami.id)
}
$cachedImages = @(@($BootstrapImage, $WorkloadImage) | Where-Object { $_ })
if ($cachedImages.Count -gt 0) {
    $pisArgs += @("--container-images") + $cachedImages
}
$pisJson = Invoke-PisAz @pisArgs
if ($LASTEXITCODE -ne 0) { throw "az aks prepared-image-specification create failed" }

# Remove rendered spec JSON containing the short-lived SAS right after submission.
if ($AuthMode -eq "sas" -and (Test-Path $scriptsSpecPath)) {
    Remove-Item -Force $scriptsSpecPath
}

$pis = $pisJson | ConvertFrom-Json
$meta = [ordered]@{
    pisId              = $pis.id
    pisVersionId       = "$($pis.id)/versions/$PisVersion"
    pisName            = $PisName
    pisVersion         = $PisVersion
    authMode           = $AuthMode
    storageAccountName = $StorageAccountName
    storageAccountId   = $sa.id
    bundleUrl          = $bundleBaseUrl
    bundleSha256       = $bundleSha
    cniSha256          = $cniSha
    agentSha256        = $agentSha
    launcherSha256     = $launcherSha
    startupMode        = $StartupMode
    bootstrapImage     = $BootstrapImage
    workloadImage      = $WorkloadImage
}
if ($uami) {
    $meta.uamiId = $uami.id
    $meta.uamiClientId = $uami.clientId
    $meta.uamiPrincipalId = $uami.principalId
}
$metaPath = Join-Path $OutDir "pis-build-meta.json"
$meta | ConvertTo-Json -Depth 4 | Set-Content -Path $metaPath -Encoding utf8
Write-Host "PIS ready: $($pis.id)"
Write-Host "Metadata written to: $metaPath"
