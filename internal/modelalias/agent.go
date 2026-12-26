package modelalias

import (
	"regexp"
	"strconv"
	"strings"
)

// AgentEligibility is a conservative admission policy, not a quality score or
// a claim that a name authenticates an upstream model. Prices and a successful
// chat response do not establish agent proficiency. Unknown families are kept
// out until an operator explicitly approves them.
func AgentEligibility(model string) (bool, string) {
	if !SelectableModel(model) {
		return false, "not_chat"
	}
	name := DisplayName(model)
	for {
		before := name
		for _, prefix := range []string{"coding-", "free-", "batch-", "fast-"} {
			name = strings.TrimPrefix(name, prefix)
		}
		if before == name {
			break
		}
	}
	compact := strings.NewReplacer("-", "", ".", "").Replace(name)
	if strings.HasPrefix(compact, "gptoss") || strings.HasPrefix(compact, "mistralnemo") {
		return false, "excluded_family"
	}
	for _, segment := range strings.Split(name, "-") {
		switch segment {
		case "distill", "distilled", "base", "nano", "tiny", "micro", "lite":
			return false, "lightweight_or_non_agent"
		}
	}
	// Only explicit TOTAL parameter counts impose a size floor. Activated MoE
	// counts (a3b/a15b) must not reject large agent models such as Qwen Coder.
	for _, match := range agentSizeRE.FindAllStringSubmatch(name, -1) {
		size, _ := strconv.ParseFloat(match[1], 64)
		if size > 0 && size < 24 {
			return false, "small_total_parameters"
		}
	}
	for _, profile := range agentProfiles {
		match := profile.name.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		major, _ := strconv.Atoi(match[1])
		minor, _ := strconv.Atoi(match[2])
		if major < profile.major || major == profile.major && minor < profile.minor {
			return false, "legacy_generation"
		}
		return true, "agent_profile"
	}
	if agentCodingSeriesRE.MatchString(name) {
		return true, "coding_agent_profile"
	}
	return false, "unverified_family"
}

var agentSizeRE = regexp.MustCompile(`(?:^|[-.])(\d+(?:\.\d+)?)b(?:$|[-.])`)
var agentCodingSeriesRE = regexp.MustCompile(`^(?:devstral(?:-|$)|grok-code-fast-[1-9][0-9]*(?:-|$))`)

type agentProfile struct {
	name         *regexp.Regexp
	major, minor int
}

// These generation floors are policy, independent of price. See
// CONFIGURATION.md for primary references and the manual admission override.
var agentProfiles = []agentProfile{
	{regexp.MustCompile(`^gpt-?(\d+)(?:\.(\d+))?(?:$|[-.])`), 4, 1},
	{regexp.MustCompile(`^o(\d+)(?:\.(\d+))?(?:$|[-.])`), 3, 0},
	{regexp.MustCompile(`^claude-sonnet-(\d+)(?:\.(\d+))?(?:$|[-.])`), 3, 7},
	{regexp.MustCompile(`^claude-(\d+)(?:\.(\d+))?-sonnet(?:$|-)`), 3, 7},
	{regexp.MustCompile(`^claude-opus-(\d+)(?:\.(\d+))?(?:$|[-.])`), 4, 0},
	{regexp.MustCompile(`^claude-(\d+)(?:\.(\d+))?-opus(?:$|-)`), 4, 0},
	{regexp.MustCompile(`^claude-haiku-(\d+)(?:\.(\d+))?(?:$|[-.])`), 4, 5},
	{regexp.MustCompile(`^gemini-(\d+)(?:\.(\d+))?(?:$|[-.])`), 2, 5},
	{regexp.MustCompile(`^deepseek-(?:chat-)?v(\d+)(?:\.(\d+))?(?:$|[-.])`), 3, 2},
	{regexp.MustCompile(`^glm-?(\d+)(?:\.(\d+))?v(?:$|[-.])`), 4, 5},
	{regexp.MustCompile(`^glm-?(\d+)(?:\.(\d+))?(?:$|[-.])`), 4, 5},
	{regexp.MustCompile(`^mimo-v(\d+)(?:\.(\d+))?(?:$|[-.])`), 2, 0},
	{regexp.MustCompile(`^minimax-m(\d+)(?:\.(\d+))?(?:$|[-.])`), 2, 0},
	{regexp.MustCompile(`^kimi-k(\d+)(?:\.(\d+))?(?:$|[-.])`), 2, 0},
	{regexp.MustCompile(`^qwen-?(\d+)(?:\.(\d+))?-coder(?:$|-)`), 3, 0},
	{regexp.MustCompile(`^step-?(\d+)(?:\.(\d+))?(?:$|[-.])`), 3, 5},
	{regexp.MustCompile(`^grok-?(\d+)(?:\.(\d+))?(?:$|[-.])`), 4, 0},
}
