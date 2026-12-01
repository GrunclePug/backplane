APP      = backplane
VERSION  = 0.1.0
PREFIX  ?= /usr/local

GO       = go
TEMPL    = $(GO) tool templ
TAILWIND = tools/tailwindcss
TAILWIND_VERSION = v4.3.1

ENV_FILE ?= .env

LDFLAGS  = -s -w -X main.Version=$(VERSION)
