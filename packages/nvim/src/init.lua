-- riteshjs-nvim: the jarrod.md owner's options and Dracula, no other plugins.
vim.o.expandtab = true
vim.o.tabstop = 2
vim.o.softtabstop = 2
vim.o.shiftwidth = 2
vim.g.mapleader = " "
vim.g.maplocalleader = ","
vim.o.swapfile = false
vim.o.number = true
vim.o.relativenumber = true
vim.o.termguicolors = true
vim.o.cursorline = true
vim.o.colorcolumn = "80,120"
vim.o.laststatus = 2
vim.o.shortmess = vim.o.shortmess .. "I"

vim.keymap.set("n", "<c-k>", ":wincmd k<CR>")
vim.keymap.set("n", "<c-j>", ":wincmd j<CR>")
vim.keymap.set("n", "<c-h>", ":wincmd h<CR>")
vim.keymap.set("n", "<c-l>", ":wincmd l<CR>")

vim.g.loaded_perl_provider = 0
vim.g.loaded_ruby_provider = 0
vim.g.loaded_python3_provider = 0
vim.g.loaded_node_provider = 0

-- dracula: the owner's colorscheme.lua config for Mofiqul/dracula.nvim, verbatim.
-- The plugin is vendored in src/nvim/dracula.nvim and loaded from packpath.
local has_truecolor = vim.opt.termguicolors:get()

local c = {
  bg = has_truecolor and "#282A36" or "#242424",
  fg = "#F8F8F2",
  bg_alt = has_truecolor and "#1E2029" or "#1C1C1C",
  bg_alt2 = "#2D2F3D",
  menu = has_truecolor and "#1E2029" or "#1C1C1C",
  visual = "#3E4452",
  comment = "#565761",
  selection = "#292A36",
  orange = "#FDC38E",
  black = "#1C1C1C",
  white = "#F8F8F2",
  green = "#50FA7B",
  gray = "#565761",
  purple = "#BD93F9",
  yellow = "#F1FA8C",
  pink = "#E48CC1",
  red = "#FF5555",
  cyan = "#8be9fd",
  bright_red = "#FF6E6E",
  bright_green = "#69FF94",
  bright_yellow = "#FFFFA5",
  bright_blue = "#D6ACFF",
  bright_magenta = "#E48CC1",
  bright_cyan = "#C69AFF",
  bright_white = "#FFFFFF",
  bright_pink = "#ffeaea",
  dark_green = "#285e3b",
  dark_red = "#c22121",
  dark_purple = "#3D3159",
  gutter_fg = "#4B5263",
  nontext = "#3B4048",
  base5 = "#6272a4",
}

require("dracula").setup({
  colors = c,

  overrides = {
    Function = { fg = c.green },
    LineNr = { fg = has_truecolor and c.base5 or c.gray },
    CurSearch = { fg = c.orange, bg = c.comment },
    CursorLine = { bg = c.bg_alt },
    CursorLineNr = { bg = c.bg_alt },

    NormalFloat = { bg = c.bg_alt },
    FloatBorder = { bg = c.bg_alt },
    FloatTitle = { bg = c.bg_alt },

    CmpItemAbbr = { bg = c.menu },
    CmpItemAbbrMatch = { fg = c.green },
    CmpItemAbbrMatchFuzzy = { fg = c.green },
    PmenuSel = { bg = c.dark_purple },

    netrwDir = { fg = c.fg },
    netrwPlain = { fg = c.fg },
    netrwExe = { fg = c.fg },

    ["@attribute"] = { fg = c.purple },
    ["@module"] = { fg = c.purple },
    ["@property"] = { fg = c.fg },
    ["@variable"] = { fg = c.fg },
    ["@variable.member"] = { fg = c.cyan },
    ["@variable.parameter"] = { fg = c.fg },
    ["@keyword.function"] = { fg = c.pink },
    ["@type"] = { fg = c.purple },
    ["@type.builtin"] = { fg = c.pink },
    ["@constant.builtin"] = { fg = c.cyan },
    ["@operator"] = { fg = c.purple },
    ["@boolean"] = { fg = c.cyan },

    NvimTreeNormal = { fg = c.fg, bg = c.menu },
    NvimTreeVertSplit = { fg = c.bg, bg = c.menu },
    NvimTreeRootFolder = { fg = c.yellow, bold = true },
    NvimTreeGitDirty = { fg = c.purple },
    NvimTreeFolderIcon = { fg = c.gray },
    NvimTreeEmptyFolderName = { fg = c.fg },
    NvimTreeGitFileDirtyHL = { fg = c.purple },

    MiniFilesNormal = { fg = c.fg, bg = c.menu },
    MiniFilesBorder = { fg = c.purple, bg = c.menu },
    MiniFilesBorderModified = {},
    MiniFilesCursorLine = { bg = c.selection },
    MiniFilesDirectory = { fg = c.white },
    MiniFilesFile = { fg = c.fg },
    MiniFilesTitle = { fg = c.yellow },
    MiniFilesTitleFocused = { fg = c.yellow },

    MiniStarterCurrent = { fg = c.fg },
    MiniStarterFooter = { fg = c.black },
    MiniStarterHeader = { fg = c.pink },
    MiniStarterInactive = { fg = c.gray },
    MiniStarterItem = { fg = c.gray },
    MiniStarterItemBullet = { fg = c.gray },
    MiniStarterItemPrefix = { fg = c.yellow },
    MiniStarterSection = { fg = c.purple },
    MiniStarterQuery = { fg = c.fg },

    NoiceSplit = { bg = c.bg_alt },
    NoicePopup = { bg = c.bg_alt },
    NoiceFormatEvent = { fg = c.fg, bg = c.bg_alt },
    NoiceFormatKind = { fg = c.fg, bg = c.bg_alt },
    NoiceFloat = { bg = c.bg_alt },
    NoiceBorder = { bg = c.bg_alt },

    DiagnosticSignInfo = { fg = c.fg },
    DiagnosticSignHint = { fg = c.fg },

    TelescopeSelection = { bg = c.dark_purple },
    TelescopeNormal = { bg = c.bg_alt },
    TelescopePromptTitle = { fg = c.purple, bg = c.bg_alt },
    TelescopePromptPrefix = { fg = c.pink, bg = c.bg_alt },
    TelescopePromptNormal = { fg = c.green, bg = c.bg_alt },
    TelescopePromptBorder = { bg = c.bg_alt },
    TelescopeResultsTitle = { fg = c.purple, bg = c.bg_alt },
    TelescopeResultsBorder = { bg = c.bg_alt },
    TelescopeResultsNormal = { bg = c.bg_alt },
    TelescopePreviewTitle = { fg = c.purple, bg = c.bg_alt },
    TelescopePreviewBorder = { bg = c.bg_alt },
    TelescopePreviewNormal = { bg = c.bg_alt },

    NeogitFilePath = { fg = c.cyan },
    NeogitDiffAddCursor = { fg = c.bright_green, bg = c.dark_green, bold = true, },
    NeogitDiffAdd = { fg = c.bright_green, bg = c.dark_green, },
    NeogitDiffAddHighlight = { fg = c.black, bg = c.green, }, -- bold = true, },
    NeogitDiffDelete = { fg = c.bright_pink, bg = c.dark_red },
    NeogitDiffDeleteCursor = { fg = c.bright_pink, bg = c.dark_red, bold = true, },
    NeogitDiffDeleteHighlight = { fg = c.black, bg = c.red },

    ColorColumn = { bg = c.bg_alt2 },

    BufferLineFill = { bg = c.bg_alt },
    BufferLineBackground = { bg = c.bg_alt },
    BufferLineBufferSelected = { bg = c.bg },
    BufferLineBufferVisible = { bg = c.bg_alt },
    BufferLineSeparator = { bg = c.bg_alt },
    BufferLineSeparatorSelected = { bg = c.bg },
    BufferLineModified = { bg = c.bg_alt },
    BufferLineModifiedSelected = { bg = c.bg },
    BufferLineCloseButton = { bg = c.bg_alt },
    BufferLineCloseButtonSelected = { bg = c.bg },
    BufferLineTab = { fg = c.gray, bg = c.bg_alt },
    BufferLineTabSelected = { fg = c.fg, bg = c.bg },
    BufferLineTabSeparator = { fg = c.purple, bg = c.bg_alt },
    BufferLineTabSeparatorSelected = { fg = c.purple, bg = c.bg },
  },
})

vim.cmd.colorscheme("dracula")

-- Writes go through the page: it saves into the site's filesystem first, and
-- only then is the editor's copy written. A refused save fails the write, so
-- the buffer stays modified and :wq does not quit.
local function save(path, data, mode)
  -- The editor's side must be writable before the page commits anything.
  vim.fn.mkdir(vim.fn.fnamemodify(path, ":h"), "p")
  local probe = assert(io.open(path, "ab"))
  probe:close()
  -- Set once the page is attached; a write before that (a startup +wq) would reach only the editor.
  local chan = vim.g.riteshjs_channel
  if not chan then error("not saved to the shell: the editor is still starting", 0) end
  local ok, err = pcall(vim.rpcrequest, chan, "riteshjs:write", path, data, mode)
  if not ok then error("not saved to the shell: " .. tostring(err):gsub("^.-: ", ""), 0) end
  local f = assert(io.open(path, mode == "append" and "ab" or "wb"))
  f:write(data)
  f:close()
end

local function text(buf, first, last)
  local lines = vim.api.nvim_buf_get_lines(buf, first, last, false)
  local eol = (vim.bo[buf].eol or vim.bo[buf].fixeol) and #lines > 0
  local nl = ({ dos = "\r\n", mac = "\r" })[vim.bo[buf].fileformat] or "\n"
  -- Neovim strips a UTF-8 byte-order mark on read and records it in 'bomb'.
  local bom = (first == 0 and vim.bo[buf].bomb) and "\239\187\191" or ""
  return bom .. table.concat(lines, nl) .. (eol and nl or "")
end

local function written(path, data)
  local n = select(2, data:gsub("\n", ""))
  vim.api.nvim_echo({ { string.format('"%s" %dL, %dB written', vim.fn.fnamemodify(path, ":~:."), n, #data) } }, false, {})
end

local group = vim.api.nvim_create_augroup("riteshjs", {})
vim.api.nvim_create_autocmd("BufWriteCmd", {
  group = group,
  callback = function(args)
    local path = vim.fn.fnamemodify(args.match, ":p")
    local data = text(args.buf, 0, -1)
    save(path, data, "truncate")
    if path == vim.fn.fnamemodify(vim.api.nvim_buf_get_name(args.buf), ":p") then vim.bo[args.buf].modified = false end
    written(path, data)
  end,
})
-- :{range}w file and :w >> file.
vim.api.nvim_create_autocmd({ "FileWriteCmd", "FileAppendCmd" }, {
  group = group,
  callback = function(args)
    local path = vim.fn.fnamemodify(args.match, ":p")
    local data = text(args.buf, vim.fn.line("'[") - 1, vim.fn.line("']"))
    -- Appended in the shell, to the shell's file: the editor's copy may be stale or missing.
    save(path, data, args.event == "FileAppendCmd" and "append" or "truncate")
    written(path, data)
  end,
})

-- File, flags, type, position.
vim.o.statusline = " %<%{bufname() == '' ? '[No Name]' : expand('%:~:.')} %m%r%= %y  %l:%c  %p%% "
