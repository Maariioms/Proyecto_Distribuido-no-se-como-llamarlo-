# k8s-demo.ps1 -> la demo de la entrega final, paso por paso
#
# uso, con el cluster arriba despues de k8s-up.ps1
#   .\scripts\k8s-demo.ps1          corre todo seguido
#   .\scripts\k8s-demo.ps1 -Pause   se detiene en cada paso pa explicar mientras lo ensenas
#
# pasos
#   1 pods         los 9 pods de los 3 microservicios
#   2 replicas     el middleware reparte entre las 3 replicas
#   3 login        pasa por mtls y deja eventos por kafka
#   4 mtls         sin certificado falla, con el del middleware pasa, con otro falla
#   5 self-healing se borra un pod y el sistema sigue
#   6 metricas     lo que ve prometheus

param(
    [switch]$Pause,
    [string]$Api = "http://localhost:9000"
)

$ErrorActionPreference = "Continue"
$root = Split-Path -Parent $PSScriptRoot
$minikube = "C:\Program Files\Kubernetes\Minikube\minikube.exe"
$certs = "$root\k8s\certs"

function K { & $minikube kubectl -- @args }

function Paso($n, $titulo) {
    Write-Host ""
    Write-Host "=== $n. $titulo ===" -ForegroundColor Magenta
}

function Espera {
    if ($Pause) { Read-Host "enter pa seguir" | Out-Null }
}

function Stop-Forward($patron) {
    Get-CimInstance Win32_Process -Filter "Name = 'minikube.exe' OR Name = 'kubectl.exe'" -ErrorAction SilentlyContinue |
        Where-Object { $_.CommandLine -match "port-forward" -and $_.CommandLine -match $patron } |
        ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
}

# curl de linux dentro de docker
# el de windows usa schannel y no acepta certificados pem de cliente
# se conecta por el nombre accounts pq es el que trae el certificado en el SAN
function Curl-Mtls([string[]]$extra) {
    # el 2>&1 y el ToString evitan que PowerShell pinte el stderr de docker como un error rojo
    docker run --rm -v "${certs}:/c:ro" curlimages/curl:latest -s -S --max-time 8 `
        --connect-to accounts:18443:host.docker.internal:18443 --cacert /c/ca.crt @extra https://accounts:18443/health 2>&1 |
        ForEach-Object { Write-Host "  $($_.ToString())" }
}

# ---------------------------------------------------------------- 1
Paso 1 "Los pods, 3 replicas por servicio"
K -n xsiam get pods
$listos = (K -n xsiam get pods --no-headers | Select-String -Pattern "^(accounts|events|status)-.* 1/1 +Running").Count
Write-Host "pods de los 3 microservicios listos: $listos de 9" -ForegroundColor Cyan
Espera

# ---------------------------------------------------------------- 2
Paso 2 "El middleware reparte entre las replicas"
Write-Host "seis consultas a /health y se ve que pod contesta cada una"
1..6 | ForEach-Object {
    $r = Invoke-RestMethod -Uri "$Api/health" -TimeoutSec 8
    Write-Host ("  {0}  ->  {1}" -f $_, $r.service_id)
}
Espera

# ---------------------------------------------------------------- 3
Paso 3 "Login por el middleware, que le habla a accounts con mTLS"
$demoUser = "k8s.demo"
try { Invoke-RestMethod -Uri "$Api/api/accounts/register" -Method Post -ContentType "application/json" -Body (@{ username = $demoUser; password = "demo1234" } | ConvertTo-Json) -TimeoutSec 8 | Out-Null } catch { }
foreach ($pass in "demo1234", "mala") {
    try {
        Invoke-WebRequest -Uri "$Api/api/accounts/login" -Method Post -ContentType "application/json" -Body (@{ username = $demoUser; password = $pass } | ConvertTo-Json) -UseBasicParsing -TimeoutSec 8 | Out-Null
        Write-Host "  login con '$pass' -> 200"
    } catch {
        Write-Host ("  login con '{0}' -> {1}" -f $pass, [int]$_.Exception.Response.StatusCode)
    }
}
Start-Sleep -Seconds 2
Write-Host "eventos que llegaron por kafka:"
(Invoke-RestMethod -Uri "$Api/api/events" -TimeoutSec 8) | Select-Object -First 4 | ForEach-Object { Write-Host ("  #{0}  {1}  {2}" -f $_.id, $_.type, $_.severity) }
Espera

# ---------------------------------------------------------------- 4
Paso 4 "mTLS directo a un pod de accounts"
$pod = K -n xsiam get pods -l app=accounts -o jsonpath="{.items[0].metadata.name}"
Write-Host "pod elegido: $pod"

# el port-forward se muere cuando el servidor rechaza una conexion
# por eso se levanta uno nuevo pa cada caso y se baja al terminar
function Probar($descripcion, [string[]]$extra) {
    Write-Host ""
    Write-Host $descripcion -ForegroundColor Yellow
    Stop-Forward "18443"
    Start-Process -WindowStyle Hidden -FilePath $minikube -ArgumentList "kubectl", "--", "-n", "xsiam", "port-forward", "pod/$pod", "18443:8443"
    Start-Sleep -Seconds 4
    Curl-Mtls $extra
    Stop-Forward "18443"
}

Probar "a) SIN certificado, debe fallar" @()
Probar "b) CON el certificado del middleware, debe pasar" @("--cert", "/c/middleware.crt", "--key", "/c/middleware.key")
Probar "c) con el certificado de status, firmado por la misma CA pero de otra identidad, debe fallar" @("--cert", "/c/status.crt", "--key", "/c/status.key")
Write-Host ""
Write-Host "con TLS 1.3 el rechazo aparece al leer la respuesta y no al conectar, es normal" -ForegroundColor DarkGray
Espera

# ---------------------------------------------------------------- 5
Paso 5 "Self-healing, se borra un pod de accounts"
$victima = K -n xsiam get pods -l app=accounts -o jsonpath="{.items[0].metadata.name}"
Write-Host "borrando $victima"
K -n xsiam delete pod $victima --wait=false | Out-Null
Write-Host "mientras tanto seguimos haciendo login:"
1..6 | ForEach-Object {
    try {
        Invoke-WebRequest -Uri "$Api/api/accounts/login" -Method Post -ContentType "application/json" -Body (@{ username = $demoUser; password = "demo1234" } | ConvertTo-Json) -UseBasicParsing -TimeoutSec 8 | Out-Null
        Write-Host "  login $_ -> 200"
    } catch {
        Write-Host ("  login {0} -> {1}" -f $_, [int]$_.Exception.Response.StatusCode)
    }
    Start-Sleep -Milliseconds 700
}
Write-Host "kubernetes ya creo otro pod:"
K -n xsiam get pods -l app=accounts
Espera

# ---------------------------------------------------------------- 6
Paso 6 "Lo que ve Prometheus"
try {
    $up = (Invoke-RestMethod -Uri "http://localhost:9090/api/v1/query?query=up" -TimeoutSec 8).data.result
    Write-Host ("  destinos arriba: {0} de {1}" -f ($up | Where-Object { $_.value[1] -eq "1" }).Count, $up.Count)
    $hs = (Invoke-RestMethod -Uri "http://localhost:9090/api/v1/query?query=sum(mtls_handshake_failures_total)" -TimeoutSec 8).data.result
    if ($hs) { Write-Host ("  handshakes mTLS rechazados: {0}" -f $hs[0].value[1]) }
} catch {
    Write-Host "  no llego a prometheus, esta el port-forward del 9090?" -ForegroundColor Red
}
Write-Host ""
Write-Host "dashboard   http://localhost:3000"
Write-Host "prometheus  http://localhost:9090"
Write-Host "jaeger      http://localhost:16686"
