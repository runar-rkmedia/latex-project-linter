package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/knadh/koanf/parsers/toml"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/providers/structs"
	"github.com/knadh/koanf/v2"
	"github.com/sc0vu/didyoumean"
	"github.com/ugent-library/bibtex"
)

var k = koanf.New(".")

func main() {
	cfgFile := "latex-project-linter.toml"
	bibFile := flag.String("bib", "ref.bib", "Points to your bib-file")
	entry := flag.String("entry", "main.tex", "Points to your entrypoint (main.tex)")
	flag.Parse()
	command := flag.Arg(0)
	if bibFile == nil || *bibFile == "" {
		flag.Usage()
		log.Fatal("bibfile is required")
	}
	if entry == nil || *entry == "" {
		flag.Usage()
		log.Fatal("bibfile is required")
	}
	entryDir, err := filepath.Abs(filepath.Dir(*entry))
	if err != nil {
		log.Fatalf("failed to resolve Directory for %q: %v", *entry, err)
	}
	debugf("using %q for bibFile and %q for entry, %q for config", *bibFile, *entry, cfgFile)
	var options CitationLinterOptions
	k.Load(structs.Provider(options, "koanf"), nil)
	// this is silly, but I dont want to bother with it
	if err = k.Load(file.Provider(cfgFile), toml.Parser()); err != nil {
		if command == "init-config" {
			if errors.Is(err, os.ErrNotExist) {
				if b, err := k.Marshal(toml.Parser()); err == nil {
					errx := os.WriteFile(cfgFile, b, 0o644)
					fmt.Printf("Wrote %q: %v (%v)\n", cfgFile, errx, err)
				}
			}
			os.Exit(0)
		}
	}
	err = k.Unmarshal("", &options)
	if err != nil {
		log.Fatalf("Error in config %q %v", cfgFile, err)
	}

	linter, err := NewCitationLinter(*bibFile, options)
	if err != nil {
		fmt.Printf("Error parsing bibliography: %v\n", err)
		os.Exit(1)
	}

	allTexFiles, err := ResolveTexIncludes(*entry)
	if err != nil {
		log.Fatal(err)
	}
	debugf("files \n - %s%v%s\n", ColorCyan, strings.Join(relativeTo(entryDir, allTexFiles...), "\n - "), ColorReset)
	// Group violations by message
	violationsByMessage := make(map[string][]struct {
		Violation CitationViolation
		FilePath  string
	})
	for _, texFile := range allTexFiles {

		content, err := os.ReadFile(texFile)
		if err != nil {
			fmt.Printf("Error reading TeX file: %v\n", err)
			os.Exit(1)
		}
		base, err := filepath.Rel(entryDir, texFile)
		if err != nil {
			log.Println("Failed to resolve path", err)
			base = texFile
		}
		lines := strings.Split(string(content), "\n")
		for lineNum := range lines {
			if v := checkItemsForPeriodEnding(lines, base, lineNum); v != nil {
				violationsByMessage[v.Message] = append(violationsByMessage[v.Message], struct {
					Violation CitationViolation
					FilePath  string
				}{*v, base})
			}
			if v := checkCaptionForPeriodEnding(lines, base, lineNum); v != nil {
				violationsByMessage[v.Message] = append(violationsByMessage[v.Message], struct {
					Violation CitationViolation
					FilePath  string
				}{*v, base})
			}
		}

		violations := linter.checkCitations(lines)
		if len(violations) == 0 {
			continue
		}
		debugf("found %d violations in %s", len(violations), texFile)

		for _, v := range violations {
			violationsByMessage[v.Message] = append(violationsByMessage[v.Message], struct {
				Violation CitationViolation
				FilePath  string
			}{v, base})
		}

	}

	// Print grouped violations
	for message, items := range violationsByMessage {

		fmt.Printf("\n%s%s%s (%d violations):\n", ColorBold+ColorRed, message, ColorReset, len(items))

		for _, item := range items {
			v := item.Violation
			base := item.FilePath

			fmt.Printf("  %s%s%s:%s%d%s:%s%d%s - %s%s%s %s%q%s\n",
				ColorCyan, base, ColorReset, // filename in cyan
				ColorYellow, v.Line, ColorReset, // line number in yellow
				ColorYellow, v.Column, ColorReset, // column number in yellow
				ColorPurple, v.Citation, ColorReset, // citation in purple
				ColorGray, v.URL(), ColorReset) // title in gray
		}
	}

	if len(violationsByMessage) > 0 {
		os.Exit(1)
	}
}

func hasRuleIgnore(ruleName string, lines []string, lineNum int) bool {
	line := lines[lineNum]
	if strings.Contains(line, fmt.Sprintf("%% ignore-%s", ruleName)) {
		return true
	}
	if strings.Contains(line, fmt.Sprintf("%% ignore-%s", ruleName)) {
		return true
	}
	if strings.Contains(line, fmt.Sprintf("%% ignore:%s", ruleName)) {
		return true
	}
	if strings.Contains(line, fmt.Sprintf("%% ignore: %s", ruleName)) {
		return true
	}
	if strings.Contains(line, fmt.Sprintf("%%ignore:%s", ruleName)) {
		return true
	}
	if strings.Contains(line, fmt.Sprintf("%%ignore: %s", ruleName)) {
		return true
	}
	ruleNameUnderScope := strings.ReplaceAll(ruleName, "-", "_")
	if strings.Contains(line, fmt.Sprintf("%% ignore_%s", ruleNameUnderScope)) {
		return true
	}
	if strings.Contains(line, fmt.Sprintf("%%ignore_%s", ruleNameUnderScope)) {
		return true
	}
	if strings.Contains(line, fmt.Sprintf("%%ignore:%s", ruleNameUnderScope)) {
		return true
	}
	if strings.Contains(line, fmt.Sprintf("%% ignore:%s", ruleNameUnderScope)) {
		return true
	}
	return false
}

func shouldIgnore(ruleName string, lines []string, lineNum int) bool {
	line := lines[lineNum]
	if isCommentedOut(line) {
		return true
	}
	return hasRuleIgnore(ruleName, lines, lineNum)
}

var (
	reItemsWithWordsAndNoPeriod = regexp.MustCompile(`\\item\s+(\S+(?:\s+\S+){3,})`)
	reCaptionNoPeriod           = regexp.MustCompile(`\\caption\{[^{}]*[^.\s]\s*\}`)
)

func hasComment(s string) bool {
	// TODO: should probably use a regex or indexing here.
	if strings.Contains(s, "%") {
		if strings.Contains(s, "\\%") {
			return false
		}

		return true
	}
	return false
}

func isCommentedOut(line string) bool {
	if strings.HasPrefix(strings.TrimSpace(line), "%") {
		return true
	}
	return false
}

func checkItemsForPeriodEnding(lines []string, fileName string, lineNum int) *CitationViolation {
	return checkRegex(lines, fileName, lineNum, "item-period", *reItemsWithWordsAndNoPeriod, func(sentence, prefix, line string, match []int) string {
		if !strings.HasSuffix(sentence, ".") && !strings.HasSuffix(sentence, ":") {
			return "Items must end with a period"
		}
		return ""
	})
}

func _checktrue(message string) matchFunc {
	return func(sentence, prefix, line string, match []int) string {
		return message
	}
}

type matchFunc func(sentence string, prefix string, line string, match []int) string

func checkCaptionForPeriodEnding(lines []string, fileName string, lineNum int) *CitationViolation {
	return checkRegex(lines, fileName, lineNum, "caption-period", *reCaptionNoPeriod, _checktrue("Caption must end with a period"))
}

func checkRegex(lines []string, fileName string, lineNum int, ruleName string, re regexp.Regexp,
	matchFunc func(sentence string, prefix string, line string, match []int) string,
) *CitationViolation {
	if shouldIgnore("no-"+ruleName, lines, lineNum) {
		return nil
	}
	line := lines[lineNum]

	matches := re.FindAllStringSubmatchIndex(line, -1)

	for _, match := range matches {
		sentence := line[match[0]:match[1]]
		prefix := line[0:match[0]]
		if hasComment(prefix) {
			return nil
		}
		message := matchFunc(sentence, prefix, line, match)
		if message == "" {
			continue
		}
		return &CitationViolation{
			BibEntry: BibEntry{},
			Line:     lineNum + 1,
			Column:   0,
			Type:     ruleName,
			Citation: line,
			Message:  message,
		}
	}
	return nil
}

// ANSI color codes
const (
	ColorReset  = "\033[0m"
	ColorRed    = "\033[31m"
	ColorGreen  = "\033[32m"
	ColorYellow = "\033[33m"
	ColorBlue   = "\033[34m"
	ColorPurple = "\033[35m"
	ColorCyan   = "\033[36m"
	ColorGray   = "\033[37m"
	ColorBold   = "\033[1m"
)

type CitationLinter struct {
	bibEntries map[string]BibEntry
	CitationLinterOptions
}
type CitationLinterOptions struct {
	AllowNoTitle                   bool `koanf:"allow_no_title"`
	AllowNoDate                    bool `koanf:"allow_no_date"`
	AllowNoPageNumbering           bool `koanf:"allow_no_page_numbering"`
	RllowNoPageNumberingOnBookLike bool `koanf:"allow_no_page_numbering_on_book_like"`
}

func NewCitationLinter(bibFile string, options CitationLinterOptions) (*CitationLinter, error) {
	f, err := os.Open(bibFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read bitex-file %s: %w", bibFile, err)
	}
	defer f.Close()

	parser := bibtex.NewParser(f)

	entries := make(map[string]BibEntry)
	for {
		x, err := parser.Next()
		if err != nil {
			return nil, nil
		}
		if x == nil {
			break
		}
		entries[x.Key] = BibEntry{*x}
	}
	return &CitationLinter{
		bibEntries:            entries,
		CitationLinterOptions: options,
	}, nil
}

type BibEntry struct {
	bibtex.Entry
}

func (b BibEntry) Field(key string) *bibtex.Field {
	for _, v := range b.Fields {
		if v.Name == key {
			return &v
		}
	}
	return nil
}

func (b BibEntry) Value(key string) string {
	v := b.Field(key)
	if v == nil {
		return ""
	}

	return b.strip(v.Value)
}

func (b BibEntry) FieldKeys() []string {
	keys := make([]string, len(b.Fields))
	for i, v := range b.Fields {
		keys[i] = v.Name
	}
	return keys
}

func (b BibEntry) Title() string {
	return b.Value("title")
}

func (b BibEntry) URL() string {
	return b.Value("file")
}

func (b BibEntry) Date() string {
	return b.Value("date")
}

func (b BibEntry) Violation(message, rawCitation string, line, column int) CitationViolation {
	return CitationViolation{
		BibEntry: b,
		Line:     line + 1,
		Column:   column + 1,
		Citation: rawCitation,
		Message:  message,
	}
}

func (b BibEntry) strip(str string) string {
	return strings.ReplaceAll(strings.ReplaceAll(str, "{{", ""), "}}", "")
}

func (cl *CitationLinter) shouldRequirePageNumber(entry BibEntry) bool {
	switch entry.Type {
	case "online", "url", "software", "misc":
		// Don't require page numbers for these
		return false
	case "book", "article", "inproceedings", "incollection", "inbook":
		// Definitely require page numbers
		return true
	case "phdthesis", "mastersthesis":
		// Theses should have page numbers unless very short
		return true
	default:
		// Default to requiring page numbers
		return true
	}
}

func (cl *CitationLinter) extractCitationKeys(citation string) []string {
	// Extract keys from \cite{key1,key2,key3}
	keyRegex := regexp.MustCompile(`\{([^}]+)\}`)
	matches := keyRegex.FindStringSubmatch(citation)
	if len(matches) < 2 {
		return nil
	}

	keys := strings.Split(matches[1], ",")
	for i, key := range keys {
		keys[i] = strings.TrimSpace(key)
	}
	return keys
}

type CitationViolation struct {
	BibEntry
	Line     int
	Column   int
	Citation string
	Type     string
	Message  string
}

func (cl *CitationLinter) checkCitations(lines []string) []CitationViolation {
	var violations []CitationViolation

	// Match all citations
	citeRegex := regexp.MustCompile(`\\(?:paren)?(?:auto)?(?:text)?cite(?:\*)?(?:\[[^\]]*\])?\{[^}]+\}`)
	// Match page numbers within citations - this should be more specific
	// pageNumberRegex := regexp.MustCompile(`\[(?:[pp]?\.\s*)?\d+(?:-\d+)?(?:\s*[,;]\s*(?:[pp]?\.\s*)?\d+(?:-\d+)?)*\]`)
	// pageNumberRegex := regexp.MustCompile(`\[(?:[pp]?\.\s*~?\s*)?\d+(?:-\d+)?(?:\s*[,;]\s*(?:[pp]?\.\s*~?\s*)?\d+(?:-\d+)?)*\]`)
	pageNumberRegex := regexp.MustCompile(`\[(?:(?:pp?)\.\s*~?\s*)?\d+(?:(?:--?|-)\d+)?(?:\s*[,;]\s*(?:(?:pp?)\.\s*~?\s*)?\d+(?:(?:--?|-)\d+)?)*\]`)

	allCitationKeys := slices.Collect(maps.Keys(cl.bibEntries))

	for lineNum, line := range lines {
		// Skip comments
		if commentIdx := strings.Index(line, "%"); commentIdx != -1 {
			line = line[:commentIdx]
		}
		ignorePagePageCite := shouldIgnore("no-page-cite", lines, lineNum)

		citations := citeRegex.FindAllString(line, -1)

		for _, citation := range citations {
			keys := cl.extractCitationKeys(citation)
			col := strings.Index(line, citation)

			// Check if this specific citation contains page numbers or empty brackets
			hasPageNumber := pageNumberRegex.MatchString(citation)
			hasEmptyBrackets := strings.Contains(citation, "[]")

			entries := make([]BibEntry, len(keys))
			for i, k := range keys {
				entry, ok := cl.bibEntries[k]
				if !ok {
					wym := didyoumean.Match(k, allCitationKeys)
					violations = append(violations, entry.Violation(fmt.Sprintf("Missing entry-key, did you mean %v", wym), citation, lineNum, col))
				}
				entries[i] = entry
			}

			for _, entry := range entries {
				if !cl.AllowNoTitle && entry.Title() == "" {
					violations = append(violations, entry.Violation("Title is required", citation, lineNum, col))
				}
				if !cl.AllowNoTitle && entry.Value("date") == "" {
					violations = append(violations, entry.Violation("Date is required", citation, lineNum, col))
				}
				if !cl.AllowNoPageNumbering && !hasPageNumber && !hasEmptyBrackets && !ignorePagePageCite {
					requiresPageNumber := cl.shouldRequirePageNumber(entry)

					if requiresPageNumber {
						violations = append(violations, entry.Violation("Missing page number (ignore with \\cite[] or % ignore:no-page-cite)", line, lineNum, col))
						break // Only report once per citation
					}
				}
			}
		}
	}

	return violations
}

func debugf(format string, a ...any) {
	if !strings.Contains(format, "\n") {
		format += "\n"
	}
	fmt.Fprintf(os.Stderr, format, a...)
}

func ResolveTexIncludes(mainFile string) ([]string, error) {
	var allFiles []string
	visited := make(map[string]bool)

	absMain, err := filepath.Abs(mainFile)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path for %s: %w", mainFile, err)
	}
	rootDir := filepath.Dir(absMain)

	err = resolveTexIncludesRecursive(mainFile, rootDir, &allFiles, visited)
	if err != nil {
		return nil, err
	}

	return allFiles, nil
}

func resolveTexIncludesRecursive(filename string, rootDir string, allFiles *[]string, visited map[string]bool) error {
	// Convert to absolute path to avoid duplicates
	absPath, err := filepath.Abs(filename)
	if err != nil {
		return fmt.Errorf("failed to get absolute path for %s: %w", filename, err)
	}

	// Skip if already processed
	if visited[absPath] {
		return nil
	}
	visited[absPath] = true

	// Add current file to list
	*allFiles = append(*allFiles, absPath)

	// Read file content
	content, err := os.ReadFile(absPath)
	if err != nil {
		return fmt.Errorf("failed to read file %s: %w", absPath, err)
	}

	// Find all include/input statements
	includes := extractTexIncludes(string(content))

	// Resolve includes relative to rootDir (where main.tex lives),
	// matching LaTeX's behavior of resolving \input paths relative
	// to the working directory, not the containing file.
	for _, include := range includes {
		if strings.Contains(include, "-words.noroff") {
			continue
		}
		if strings.Contains(include, "extensions") {
			continue
		}
		includePath := resolveIncludePath(include, rootDir)
		if err := resolveTexIncludesRecursive(includePath, rootDir, allFiles, visited); err != nil {
			return err
		}
	}

	return nil
}

func resolveIncludePath(includePath, baseDir string) string {
	// If path is already absolute, use it
	if filepath.IsAbs(includePath) {
		return ensureTexExtension(includePath)
	}

	// Resolve relative to base directory
	fullPath := filepath.Join(baseDir, includePath)
	return ensureTexExtension(fullPath)
}

func ensureTexExtension(path string) string {
	// Add .tex extension if not present
	if !strings.HasSuffix(strings.ToLower(path), ".tex") {
		return path + ".tex"
	}
	return path
}

func extractTexIncludes(content string) []string {
	var includes []string
	lines := strings.Split(content, "\n")

	// Regex for \input{file} and \include{file}
	includeRegex := regexp.MustCompile(`\\(?:input|include|subfile)\s*\{([^}]+)\}`)

	for _, line := range lines {
		// Skip comments
		if commentIdx := strings.Index(line, "%"); commentIdx != -1 {
			line = line[:commentIdx]
		}

		matches := includeRegex.FindAllStringSubmatch(line, -1)
		for _, match := range matches {
			if len(match) > 1 {
				includes = append(includes, strings.TrimSpace(match[1]))
			}
		}
	}

	return includes
}

func relativeTo(base string, paths ...string) []string {
	relative := make([]string, len(paths))
	for i, v := range paths {
		if r, err := filepath.Rel(base, v); err == nil {
			relative[i] = r
		} else {
			debugf("failed to find relative path for %q: %v", v, err)
			relative[i] = v

		}
	}

	return relative
}
