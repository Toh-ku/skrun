package tui

import "github.com/charmbracelet/lipgloss"

const maskedSecretDisplay = "********"

type themeStyles struct {
	headerBar    lipgloss.Style
	brand        lipgloss.Style
	tabActive    lipgloss.Style
	tabInactive  lipgloss.Style
	tableHeader  lipgloss.Style
	rowNormal    lipgloss.Style
	rowSelected  lipgloss.Style
	detailBox    lipgloss.Style
	detailTitle  lipgloss.Style
	badgeOK      lipgloss.Style
	badgeError   lipgloss.Style
	badgeBlocked lipgloss.Style
	badgeMuted   lipgloss.Style
	bannerInfo   lipgloss.Style
	bannerWarn   lipgloss.Style
	bannerError  lipgloss.Style
	footer       lipgloss.Style
	muted        lipgloss.Style
}

func defaultStyles() themeStyles {
	return themeStyles{
		headerBar: lipgloss.NewStyle().
			BorderStyle(lipgloss.NormalBorder()).
			BorderBottom(true).
			BorderForeground(lipgloss.Color("240")).
			MarginBottom(1),
		brand: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("39")).
			PaddingRight(2),
		tabActive: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("15")).
			Background(lipgloss.Color("62")).
			Padding(0, 1).
			MarginRight(1),
		tabInactive: lipgloss.NewStyle().
			Foreground(lipgloss.Color("248")).
			Padding(0, 1).
			MarginRight(1),
		tableHeader: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("117")),
		rowNormal: lipgloss.NewStyle().
			Foreground(lipgloss.Color("252")),
		rowSelected: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("15")).
			Background(lipgloss.Color("237")),
		detailBox: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("240")).
			Padding(0, 1).
			MarginTop(1),
		detailTitle: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("117")),
		badgeOK: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("42")),
		badgeError: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("214")),
		badgeBlocked: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("196")),
		badgeMuted: lipgloss.NewStyle().
			Foreground(lipgloss.Color("244")),
		bannerInfo: lipgloss.NewStyle().
			Foreground(lipgloss.Color("42")).
			Bold(true),
		bannerWarn: lipgloss.NewStyle().
			Foreground(lipgloss.Color("214")).
			Bold(true),
		bannerError: lipgloss.NewStyle().
			Foreground(lipgloss.Color("196")).
			Bold(true),
		footer: lipgloss.NewStyle().
			Foreground(lipgloss.Color("245")).
			MarginTop(1),
		muted: lipgloss.NewStyle().
			Foreground(lipgloss.Color("244")),
	}
}
