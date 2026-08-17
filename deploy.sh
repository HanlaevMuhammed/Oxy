#!/bin/bash
cd /root/Oxy
go build -o /usr/local/bin/oxy-server main.go
systemctl restart oxy
systemctl status oxy
