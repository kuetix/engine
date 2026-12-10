#!/usr/bin/env bash

cd /Users/anare/Projects/kuetix/engine
demo_store=$(mktemp -d)

echo "Path: $demo_store"

go run ./cmd/selective-demo init --store "$demo_store"
echo -n "1:"
ls -la $demo_store
cat $demo_store/*
go run ./cmd/selective-demo patch --store "$demo_store" --expected-revision 1
echo -n "2:"
ls -la $demo_store
cat $demo_store/*
go run ./cmd/selective-demo resume --store "$demo_store"
echo -n "3:"
ls -la $demo_store
cat $demo_store/*
go run ./cmd/selective-demo history --store "$demo_store"
echo -n "4:"
ls -la $demo_store
cat $demo_store/*
