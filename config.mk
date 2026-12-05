APP      = backplane
VERSION  = 0.15.0
PREFIX  ?= /usr/local

GO       = go
TEMPL    = $(GO) tool templ
TAILWIND = tools/tailwindcss
TAILWIND_VERSION = v4.3.1
TAILWIND_SHA256_X64   = 2526d063ba03b71f9a3ea7d5cee14f0aec147f117f222d5adc97b1d736d45999
TAILWIND_SHA256_ARM64 = 3d662377a86d71c43b549dc06b90db4586b4acd412bf827a3268e951661e5adf

ENV_FILE ?= .env

LDFLAGS  = -s -w -X main.Version=$(VERSION)
