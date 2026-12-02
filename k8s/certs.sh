#!/bin/sh
# certs.sh -> genera la CA y un certificado por servicio, como el certs.sh del K8_Lab del profe
# se corre DENTRO de un contenedor con openssl, ver scripts/k8s-up.ps1
# los archivos quedan en /certs y esa carpeta esta en el .gitignore
#
#   ca.crt / ca.key           la autoridad que firma todo
#   accounts events status    certificados de SERVIDOR, EKU serverAuth, con el nombre del Service como SAN
#   middleware                certificado de CLIENTE, EKU clientAuth, es el unico que los backends aceptan
set -e
cd /certs
rm -f *.crt *.key *.csr *.ext *.srl

# la CA, 4096 bits y marcada como CA con permiso de firmar certificados
openssl genrsa -out ca.key 4096
openssl req -x509 -new -nodes -key ca.key -sha256 -days 365 -subj "/CN=XSIAM-CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" \
  -out ca.crt

# emite un certificado hoja firmado por la CA
#   $1 nombre y CN    $2 extendedKeyUsage    $3 subjectAltName
# el SAN lleva nombres DNS y no IPs pq la IP de un pod cambia en cada reinicio
issue() {
  name=$1
  eku=$2
  san=$3
  openssl genrsa -out "$name.key" 2048
  openssl req -new -key "$name.key" -subj "/CN=$name" -out "$name.csr"
  {
    echo "basicConstraints=critical,CA:FALSE"
    echo "keyUsage=critical,digitalSignature,keyEncipherment"
    echo "extendedKeyUsage=$eku"
    echo "subjectAltName=$san"
  } > "$name.ext"
  openssl x509 -req -in "$name.csr" -CA ca.crt -CAkey ca.key -CAcreateserial \
    -out "$name.crt" -days 365 -sha256 -extfile "$name.ext"
}

issue accounts   serverAuth "DNS:accounts,DNS:accounts.xsiam.svc.cluster.local,DNS:localhost"
issue events     serverAuth "DNS:events,DNS:events.xsiam.svc.cluster.local,DNS:localhost"
issue status     serverAuth "DNS:status,DNS:status.xsiam.svc.cluster.local,DNS:localhost"
issue middleware clientAuth "DNS:middleware"

rm -f *.csr *.ext *.srl
chmod 644 *.crt *.key
echo "certificados listos"
ls -1 /certs
