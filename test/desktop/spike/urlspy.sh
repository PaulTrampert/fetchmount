#!/bin/bash
# S0 spike: fake default browser. Records every URL handed to it.
echo "$(date +%T) $*" >> "$HOME/opened-urls.log"
