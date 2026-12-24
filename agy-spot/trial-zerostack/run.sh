#!/bin/bash
# Run inside the image.
export GEMINI_API_KEY=not-a-key
python3 /trial/fake.py 2> /tmp/fake.log & sleep 1
echo "== one prompt"; timeout 60 zerostack -p --no-session --accept-all "Go." ; echo "exit $?"
rm -f note.txt; echo "== driven by a program (ACP)"; timeout 60 python3 /trial/drive.py; code=$?
echo "== what the stand-ins saw"; cut -c1-700 /tmp/fake.log
kill %1; exit $code
