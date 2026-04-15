#!/bin/bash
#
# File Server Validation Script
# Checks code structure, syntax, and common issues
#

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m'

log_pass() { echo -e "${GREEN}✓${NC} $1"; }
log_fail() { echo -e "${RED}✗${NC} $1"; }
log_warn() { echo -e "${YELLOW}⚠${NC} $1"; }

ERRORS=0

echo "🔍 File Server Validation"
echo "========================="
echo ""

# Check if main.go exists
if [ -f "main.go" ]; then
    log_pass "main.go exists"
else
    log_fail "main.go not found"
    ((ERRORS++))
fi

# Check for Go syntax errors (if Go is installed)
if command -v go &> /dev/null; then
    echo ""
    echo "Checking Go syntax..."
    if go build -o /dev/null main.go 2>/dev/null; then
        log_pass "Go syntax is valid"
    else
        log_fail "Go syntax errors found"
        ((ERRORS++))
    fi
else
    log_warn "Go not installed, skipping syntax check"
fi

# Check for common Go issues
echo ""
echo "Checking for common issues..."

# Check for unclosed quotes in CSP header
if grep -n 'Content-Security-Policy.*""' main.go 2>/dev/null; then
    log_fail "Found unclosed quotes in CSP header"
    ((ERRORS++))
else
    log_pass "CSP header syntax looks correct"
fi

# Check for proper error handling
if grep -q 'if err != nil' main.go; then
    log_pass "Error handling present"
else
    log_warn "No error handling found"
fi

# Check shell scripts for syntax errors
echo ""
echo "Checking shell scripts..."

for script in security-group.sh start.sh; do
    if [ -f "$script" ]; then
        if bash -n "$script" 2>/dev/null; then
            log_pass "$script syntax is valid"
        else
            log_fail "$script has syntax errors"
            ((ERRORS++))
        fi
    fi
done

# Check for required files
echo ""
echo "Checking required files..."

REQUIRED_FILES=("main.go" "security-group.sh" "start.sh" "README.md" ".gitignore")
for file in "${REQUIRED_FILES[@]}"; do
    if [ -f "$file" ]; then
        log_pass "$file exists"
    else
        log_warn "$file not found (optional)"
    fi
done

# Check for .env file (should NOT exist)
if [ -f ".env" ]; then
    log_warn ".env file exists (make sure it's in .gitignore)"
else
    log_pass ".env not found (good - using .env.example)"
fi

# Check file permissions
echo ""
echo "Checking file permissions..."

if [ -f "start.sh" ] && [ -x "start.sh" ]; then
    log_pass "start.sh is executable"
else
    log_warn "start.sh should be executable (chmod +x start.sh)"
fi

if [ -f "security-group.sh" ] && [ -x "security-group.sh" ]; then
    log_pass "security-group.sh is executable"
else
    log_warn "security-group.sh should be executable (chmod +x security-group.sh)"
fi

# Summary
echo ""
echo "========================="
if [ $ERRORS -eq 0 ]; then
    echo -e "${GREEN}✅ All checks passed!${NC}"
    exit 0
else
    echo -e "${RED}❌ Found $ERRORS error(s)${NC}"
    exit 1
fi
